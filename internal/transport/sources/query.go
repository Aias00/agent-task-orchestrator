// Package sources joins authorized public reads without owning task state.
package sources

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Reader is bound to one authority and principal at composition time.
// Only public read operations can be selected.
type Reader interface {
	Read(context.Context, ports.Operation, map[string]any) envelope.Result
}

// ReadFunc adapts an existing authorized dispatcher to a reader.
type ReadFunc func(context.Context, ports.Operation, map[string]any) envelope.Result

func (f ReadFunc) Read(ctx context.Context, op ports.Operation, args document) envelope.Result {
	return f(ctx, op, args)
}

type Source struct {
	ID        string
	Authority ports.Authority
	Reader    Reader
}

type boundReader struct {
	Reader
	binding ports.SHA256
}

// BindPolicy scopes aggregate cursors to a transport's grant and endpoint.
func (src Source) BindPolicy(policy ports.SHA256) Source {
	src.Reader = boundReader{Reader: src.Reader, binding: policy}
	return src
}

func (src Source) binding() ports.SHA256 {
	r, _ := src.Reader.(boundReader)
	return r.binding
}

func (src Source) boardView() ports.SHA256 {
	reader := src.Reader
	if r, ok := reader.(boundReader); ok {
		reader = r.Reader
	}
	if v, ok := reader.(interface{ BoardView() ports.SHA256 }); ok {
		return v.BoardView()
	}
	return ""
}

type Set []Source

// TaskRef identifies a task at its authority. Local placement IDs and node
// instances are observations and do not participate in the reference.
type TaskRef struct {
	Source string
	Task   ports.TaskID
}

func (ref TaskRef) String() string { return ref.Source + ":" + string(ref.Task) }

// ParseRef parses a qualified reference. Set.Query also accepts legacy bare IDs.
func ParseRef(raw string) (TaskRef, error) {
	source, id, ok := strings.Cut(raw, ":")
	if !ok || !contract.ValidAlias(source) || !contract.ValidID(id, "task") {
		return TaskRef{}, contract.Error(ports.ErrUsage, nil)
	}
	return TaskRef{Source: source, Task: ports.TaskID(id)}, nil
}

type document = map[string]any

// Keep integer evidence and revisions exact across the public JSON boundary.
func decode(raw json.RawMessage, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(dst)
}

func failure(code ports.ErrorCode) envelope.Result {
	return envelope.Fail(code, "", nil)
}

func code(r envelope.Result) ports.ErrorCode {
	if r.Error == nil {
		return ports.ErrNodeUnavailable
	}
	return envelope.SafeCode(r.Error.Code)
}

func bindRef(row document, id string) {
	row["task_source"] = id
	for _, field := range []string{"task", "parent_task", "child_task", "root_task", "upstream_task", "from_task", "to_task"} {
		if task, ok := row[field+"_id"].(string); ok {
			row[field+"_ref"] = TaskRef{Source: id, Task: ports.TaskID(task)}.String()
		}
	}
}

// Attach references only to public task links. Keep signed evidence and
// decision occurrences intact so the owning service can verify them.
func bind(row document, id string) {
	bindRef(row, id)
	for _, key := range []string{"dependencies", "waiting_on", "depends_on", "depended_by", "waiting_for"} {
		links, _ := row[key].([]any)
		for _, value := range links {
			if link, ok := value.(document); ok && (link["task_id"] != nil || link["upstream_task_id"] != nil) {
				bindRef(link, id)
			}
		}
	}
}

func bindTarget(doc document, source string, op ports.Operation, args document) error {
	// Some authorized subresources (for example activity) omit the target
	// on the wire. Use the checked selector only when the ID is absent.
	if op == ports.OpDecisionReceipt {
		occurrence, _ := doc["occurrence"].(document)
		id := args["task_id"]
		if args["child_task_id"] != nil {
			id = args["child_task_id"]
		}
		if occurrence == nil || occurrence["task_id"] != id || occurrence["occurrence_id"] != args["occurrence_id"] {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		doc["task_id"] = id
	}
	if op == ports.OpReceipts {
		if doc["parent_id"] != args["task_id"] || doc["consumer"] != args["consumer"] {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		if id := args["receipt_id"]; id != nil {
			receipt, _ := doc["receipt"].(document)
			if receipt == nil || receipt["receipt_id"] != id {
				return contract.Error(ports.ErrBindingChanged, nil)
			}
			bindRef(receipt, source)
		}
		bindRows(doc["receipts"], source)
	}
	if op == ports.OpTaskSurface {
		row, _ := doc["task"].(document)
		if row == nil || row["task_id"] != args["task_id"] && row["task_id"] != args["child_task_id"] {
			return contract.Error(ports.ErrStateCorrupt, nil)
		}
		bind(row, source)
	}
	if doc["task_id"] == nil && op != ports.OpStatus && op != ports.OpInbox {
		doc["task_id"] = args["task_id"]
		if child := args["child_task_id"]; child != nil {
			doc["task_id"] = child
		}
	}
	id, ok := doc["task_id"].(string)
	if args["task_id"] != nil && (!ok || id != args["task_id"] && id != args["child_task_id"]) {
		return contract.Error(ports.ErrStateCorrupt, nil)
	}
	child := args["child_task_id"]
	if op == ports.OpStatus && child != nil && (id != child || doc["parent_task_id"] != args["task_id"]) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	bind(doc, source)
	if op == ports.OpStatus {
		// A status question always belongs to the selected public task.
		// A peer must translate replica IDs before returning its document.
		if raw := doc["pending"]; raw != nil {
			rows, ok := raw.([]any)
			if !ok {
				return contract.Error(ports.ErrStateCorrupt, nil)
			}
			for _, value := range rows {
				row, ok := value.(document)
				if !ok || row["task_id"] != nil && row["task_id"] != id {
					return contract.Error(ports.ErrBindingChanged, nil)
				}
				if o, ok := row["occurrence"].(document); ok && o["task_id"] != id {
					return contract.Error(ports.ErrBindingChanged, nil)
				}
				row["task_id"] = id
				bindRef(row, source)
			}
		}
		bindRows(doc["unavailable"], source)
		if final, ok := doc["final_acceptance"].(document); ok {
			bind(final, source)
		}
	}
	if op == ports.OpTaskSurface {
		if page, ok := doc["inbox"].(document); ok {
			bindRows(page["requests"], source)
		}
	}
	if parent := args["task_id"]; args["child_task_id"] != nil && id != parent {
		doc["parent_task_ref"] = source + ":" + parent.(string)
	}
	if op == ports.OpStatus && (args["overview"] == true || args["overview"] == "true") {
		bindGroup(doc, source)
	}
	for _, field := range []string{"requests", "unavailable", "children", "members", "missing_sources"} {
		rows, _ := doc[field].([]any)
		for _, value := range rows {
			row, ok := value.(document)
			if !ok || row["task_id"] == nil {
				continue
			}
			if op == ports.OpInbox && field == "requests" {
				if child != nil && row["task_id"] != child {
					return contract.Error(ports.ErrBindingChanged, nil)
				}
				if o, ok := row["occurrence"].(document); ok && (o["task_id"] != row["task_id"] || o["question_id"] != row["request_id"]) {
					return contract.Error(ports.ErrBindingChanged, nil)
				}
			}
			bind(row, source)
			// A targeted inbox page names the parent at the top and
			// each member on its own request or observation gap.
			if op == ports.OpInbox && id != "" && row["task_id"] != id {
				row["parent_task_ref"] = doc["task_ref"]
			}
		}
	}
	for _, field := range []string{"parent", "final_acceptance", "final_repair"} {
		if task, ok := doc[field].(document); ok && task["task_id"] != nil {
			bind(task, source)
		}
	}
	return nil
}

func collision(ids []string) envelope.Result {
	return envelope.Fail(ports.ErrTaskIDCollision, "Specify --source with one of: "+strings.Join(ids, ", "), nil)
}

// A missing member or filtered page does not prove that this root ID is
// invisible. Probe through each reader's own authorized status projection.
func (set Set) otherOwners(ctx context.Context, root any, matches []string) ([]string, ports.ErrorCode) {
	var unavailable ports.ErrorCode
	for _, src := range set {
		owner := src.Reader.Read(ctx, ports.OpStatus, document{"task_id": root})
		if owner.OK {
			matches = append(matches, src.ID)
		} else if reason := code(owner); reason != ports.ErrNotFound {
			unavailable = reason
		}
	}
	return matches, unavailable
}

// Selection resolves all qualified references before opening any source.
// A local path or history view must never be sent to a controller.
type Selection struct {
	MCP         bool
	HideAnswers bool
	id          string
	authority   ports.Authority
	args        document
	op          ports.Operation
}

func Select(op ports.Operation, args document, selected string) (Selection, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	if !catalog.SourceRead(op) {
		return Selection{}, bad
	}
	params := make(document, len(args))
	maps.Copy(params, args)
	args = params
	for _, key := range []string{"task_id", "parent_task_id", "child_task_id", "root_task_id"} {
		raw, _ := args[key].(string)
		if !strings.Contains(raw, ":") {
			continue
		}
		ref, err := ParseRef(raw)
		if err != nil || selected != "" && selected != ref.Source {
			return Selection{}, bad
		}
		selected, args[key] = ref.Source, string(ref.Task)
	}
	if repo, ok := args["repo"].(string); ok && !contract.ValidAlias(repo) {
		return Selection{}, bad
	}
	q := Selection{id: selected, args: args, op: op}
	if args["local_repo_path"] != nil || args["history_view"] != nil || op == ports.OpInbox && args["task_id"] == nil {
		q.authority = ports.LocalAuthority
	}
	if args["node"] != nil {
		if q.authority == ports.LocalAuthority {
			return Selection{}, bad
		}
		q.authority = ports.ClusterAuthority
	}
	return q, nil
}

func (q Selection) Includes(id string, authority ports.Authority) bool {
	return (q.id == "" || q.id == id) && (q.authority == "" || q.authority == authority)
}

// Query uses only the selected readers, even when given the full registry.
func (set Set) Query(ctx context.Context, q Selection) envelope.Result {
	op, args := q.op, maps.Clone(q.args)
	var readers Set
	for _, source := range set {
		if q.Includes(source.ID, source.Authority) {
			readers = append(readers, source)
		}
	}
	if len(readers) == 0 || op == "" {
		return failure(ports.ErrUsage)
	}
	if op == ports.OpExecutionBoard {
		return readers.board(ctx, args, q.HideAnswers)
	}
	if op == ports.OpList || op == ports.OpActionItems {
		return readers.page(ctx, op, args, q.MCP)
	}
	if len(readers) > 1 && op != ports.OpStatus && op != ports.OpInbox {
		// Trace and activity cursors belong to exactly one service.
		return failure(ports.ErrUsage)
	}
	check := validate.Arguments
	if len(readers) == 1 && readers[0].Authority == ports.ClusterAuthority {
		check = validate.ClusterArguments
	}
	if op == ports.OpInbox && args["task_id"] == nil {
		if readers[0].binding() != "" {
			return failure(ports.ErrUsage)
		}
		if len(readers) != 1 || readers[0].Authority != ports.LocalAuthority {
			return failure(ports.ErrUsage)
		}
		check = validate.LocalCLIArguments
	}
	if q.MCP {
		check = func(op ports.Operation, a document) (document, error) {
			return validate.MCPArguments(op, a, len(readers) == 1 && readers[0].Authority == ports.ClusterAuthority)
		}
	}
	if _, err := check(op, args); err != nil {
		return envelope.FromError(err)
	}
	var match envelope.Result
	var unavailable ports.ErrorCode
	var matches []string
	var missingMembers Set
	for _, src := range readers {
		r := src.Reader.Read(ctx, op, maps.Clone(args))
		// A controller can own an authorized task before its worker has
		// created an execution row. An absent inbox is then inconclusive.
		if op == ports.OpInbox && len(readers) > 1 && src.Authority == ports.ClusterAuthority && !r.OK && code(r) == ports.ErrNotFound {
			target := document{"task_id": args["task_id"]}
			if child, ok := args["child_task_id"]; ok {
				target["child_task_id"] = child
			}
			owner := src.Reader.Read(ctx, ports.OpStatus, target)
			if owner.OK {
				matches = append(matches, src.ID)
				unavailable = ports.ErrNodeUnavailable
				continue
			}
			r = owner
		}
		if !r.OK {
			reason := code(r)
			if args["child_task_id"] != nil && len(readers) > 1 &&
				(reason == ports.ErrNotFound || reason == ports.ErrParentTaskControl || reason == ports.ErrUsage) {
				missingMembers = append(missingMembers, src)
			}
			if reason != ports.ErrNotFound {
				unavailable = reason
			}
			continue
		}
		var doc document
		if decode(r.Data, &doc) != nil || doc == nil {
			return failure(ports.ErrStateCorrupt)
		}
		if err := bindTarget(doc, src.ID, op, args); err != nil {
			return envelope.FromError(err)
		}
		match = envelope.OK(doc)
		match.IngressID, match.IngressState = r.IngressID, r.IngressState
		matches = append(matches, src.ID)
	}
	// The same bare parent ID may name two different graphs. A member
	// missing from one graph does not disambiguate its parent. Probe only
	// authorized root status, and only if there is a candidate to return.
	if len(matches) == 1 {
		var reason ports.ErrorCode
		matches, reason = missingMembers.otherOwners(ctx, args["task_id"], matches)
		if reason != "" {
			unavailable = reason
		}
	}
	if len(matches) > 1 {
		return collision(matches)
	}
	// Never guess the owner of a bare ID while another authority is unreachable.
	if unavailable != "" {
		return envelope.Fail(unavailable, "Incomplete source lookup. Retry or specify --source.", nil)
	}
	if len(matches) == 0 {
		return failure(ports.ErrNotFound)
	}
	return match
}
