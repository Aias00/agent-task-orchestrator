package sources

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

type sourcePage struct {
	ViewDigest ports.SHA256 `json:"view_digest"`
	Tasks      []document   `json:"tasks"`
	Items      []document   `json:"items"`
	Gaps       []document   `json:"missing_sources"`
	More       bool         `json:"has_more"`
	Next       string       `json:"next_cursor"`
	Count      int          `json:"count"`
}

type problem struct {
	ID   string          `json:"task_source"`
	Code ports.ErrorCode `json:"code"`
}

type position struct {
	Binding ports.SHA256 `json:"binding"`
	// A present, empty entry is an authorized contributor whose first
	// task has not been consumed. Absent namespaces must stay absent.
	After map[string]string `json:"after"`
	Scope ports.SHA256      `json:"scope"`
}

func (set Set) page(ctx context.Context, op ports.Operation, args document, mcp bool) envelope.Result {
	cursor, _ := args["cursor"].(string)
	if _, given := args["cursor"]; given && (cursor == "" || op == ports.OpActionItems && !contract.ValidSHA(ports.SHA256(cursor))) {
		return failure(ports.ErrUsage)
	}
	delete(args, "cursor")
	check := validate.LocalCLIArguments
	if len(set) > 0 && set[0].binding() != "" {
		check = validate.Arguments
	}
	if args["node"] != nil {
		check = validate.ClusterArguments
	}
	if mcp {
		check = func(operation ports.Operation, a document) (document, error) {
			return validate.MCPArguments(operation, a, args["node"] != nil)
		}
	}
	checked, err := check(op, args)
	if err != nil {
		return envelope.FromError(err)
	}
	limit, ok := checked["limit"].(int64)
	if !ok {
		limit = 50
	}
	delete(checked, "limit")
	ids := make(map[string]ports.Authority, len(set))
	for _, src := range set {
		ids[src.ID] = src.Authority
	}
	bindings := map[string]ports.SHA256{}
	for _, src := range set {
		if src.binding() != "" {
			bindings[src.ID] = src.binding()
		}
	}
	selectors := []any{op, checked, ids}
	if len(bindings) > 0 {
		selectors = append(selectors, bindings)
	}
	scope, err := contract.Digest(selectors)
	if err != nil {
		return envelope.FromError(err)
	}
	var pos position
	if cursor != "" && op == ports.OpList {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || json.Unmarshal(raw, &pos) != nil || pos.After == nil || pos.Scope != scope {
			return failure(ports.ErrStaleRequest)
		}
		for id, after := range pos.After {
			if ids[id] == "" || after != "" && !contract.ValidID(after, "task") {
				return failure(ports.ErrStaleRequest)
			}
		}
	} else {
		pos = position{After: map[string]string{}, Scope: scope}
	}
	rows, gaps := []document{}, []document{}
	problems := []problem{}
	more := false
	var matches []string
	var missingParents Set
	views := make(map[string]ports.SHA256)
	for _, src := range set {
		var page sourcePage
		var reason ports.ErrorCode
		if op == ports.OpList {
			page, reason = readList(ctx, src, checked, pos.After[src.ID], int(limit))
		} else {
			page, reason = readActions(ctx, src, checked)
		}
		if op == ports.OpList && cursor != "" {
			_, wasVisible := pos.After[src.ID]
			if reason == ports.ErrNotFound && wasVisible || reason == "" && !wasVisible {
				return failure(ports.ErrStaleRequest)
			}
		}
		if reason != "" {
			// Selectors live in each authority's visible namespace.
			if reason == ports.ErrNotFound && len(set) > 1 && (checked["repo"] != nil || checked["parent_task_id"] != nil || checked["node"] != nil) {
				if checked["parent_task_id"] != nil {
					missingParents = append(missingParents, src)
				}
				continue
			}
			problems = append(problems, problem{src.ID, reason})
			continue
		}
		matches = append(matches, src.ID)
		views[src.ID] = page.ViewDigest
		if op == ports.OpList && cursor == "" {
			pos.After[src.ID] = ""
		}
		rows = append(rows, page.Tasks...)
		rows = append(rows, page.Items...)
		gaps = append(gaps, page.Gaps...)
		more = more || page.More
	}
	if root := checked["parent_task_id"]; root != nil && len(matches) > 0 {
		owners, reason := missingParents.otherOwners(ctx, root, matches)
		if len(owners) > 1 {
			return collision(owners)
		}
		if reason != "" {
			if cursor != "" {
				return failure(ports.ErrStaleRequest)
			}
			return failure(reason)
		}
	}
	if len(problems) > 0 {
		if cursor != "" {
			return failure(ports.ErrStaleRequest)
		}
		if len(rows) == 0 || checked["parent_task_id"] != nil {
			return failure(problems[0].Code)
		}
	}
	if len(matches) == 0 {
		return failure(ports.ErrNotFound)
	}
	// Every contributing source must attest its view before we issue or
	// accept a continuation. A partial response has no continuation.
	needsCursor := len(problems) == 0 && (len(rows) > int(limit) || op == ports.OpList && more)
	if cursor != "" || needsCursor {
		for _, view := range views {
			if !contract.ValidSHA(view) {
				if cursor != "" {
					return failure(ports.ErrStaleRequest)
				}
				return failure(ports.ErrUnsupportedCapability)
			}
		}
	}
	slices.SortStableFunc(rows, func(a, b document) int {
		return cmp.Or(cmp.Compare(a["task_id"].(string), b["task_id"].(string)),
			cmp.Compare(a["task_source"].(string), b["task_source"].(string)))
	})
	out := document{"partial": len(problems) > 0 || len(gaps) > 0, "source_errors": problems, "next_cursor": nil}
	if len(bindings) != 0 {
		out["sources"] = slices.Sorted(maps.Keys(bindings))
		if len(set) == 1 {
			out["task_source"] = set[0].ID
		}
	}
	if op == ports.OpList {
		// Include successful empty and unconsumed pages. A grant change
		// can reveal tasks on either side of a source's current position.
		more = more || len(rows) > int(limit)
		if cursor != "" {
			binding, err := contract.Digest([]any{scope, views, pos.After})
			if err != nil {
				return envelope.FromError(err)
			}
			if binding != pos.Binding {
				return failure(ports.ErrStaleRequest)
			}
		}
		rows = rows[:min(len(rows), int(limit))]
		if more && len(problems) == 0 {
			for _, row := range rows {
				pos.After[row["task_source"].(string)] = row["task_id"].(string)
			}
			pos.Binding, err = contract.Digest([]any{scope, views, pos.After})
			if err != nil {
				return envelope.FromError(err)
			}
			raw, _ := json.Marshal(pos)
			out["next_cursor"] = base64.RawURLEncoding.EncodeToString(raw)
		}
		out["tasks"], out["has_more"] = rows, more
		return envelope.OK(out)
	}
	return actionPage(out, rows, gaps, scope, views, cursor, int(limit), len(problems) == 0)
}

// Fetch only a bounded prefix per authority. Advance only the positions that
// actually made it onto the merged page, including on equal task IDs.
func readList(ctx context.Context, src Source, filters document, after string, limit int) (sourcePage, ports.ErrorCode) {
	args := maps.Clone(filters)
	args["limit"] = int64(limit)
	if after != "" {
		args["cursor"] = after
	}
	r := src.Reader.Read(ctx, ports.OpList, args)
	if !r.OK {
		return sourcePage{}, code(r)
	}
	var p sourcePage
	if decode(r.Data, &p) != nil || p.Tasks == nil || len(p.Tasks) > limit {
		return sourcePage{}, ports.ErrStateCorrupt
	}
	for _, row := range p.Tasks {
		task, _ := row["task_id"].(string)
		if !contract.ValidID(task, "task") || task <= after {
			return sourcePage{}, ports.ErrStateCorrupt
		}
		bind(row, src.ID)
		after = task
	}
	if p.More && (len(p.Tasks) == 0 || p.Next != after) || !p.More && p.Next != "" {
		return sourcePage{}, ports.ErrStateCorrupt
	}
	p.Items, p.Gaps = nil, nil
	return p, ""
}

// Each authority validates its own observation cursor. Discard the whole
// contribution if that authorized snapshot changes between backend pages.
func readActions(ctx context.Context, src Source, filters document) (sourcePage, ports.ErrorCode) {
	args := maps.Clone(filters)
	args["limit"] = int64(100)
	var out sourcePage
	seen := map[string]bool{}
	for {
		r := src.Reader.Read(ctx, ports.OpActionItems, args)
		if !r.OK {
			// A namespace that has already returned a page cannot be
			// treated as absent if it disappears during the scan.
			if args["cursor"] != nil && code(r) == ports.ErrNotFound {
				return sourcePage{}, ports.ErrStaleRequest
			}
			return sourcePage{}, code(r)
		}
		var p sourcePage
		if decode(r.Data, &p) != nil || p.Items == nil || p.Gaps == nil || len(p.Items) > 100 || p.More != (p.Next != "") || seen[p.Next] {
			return sourcePage{}, ports.ErrStateCorrupt
		}
		if args["cursor"] == nil {
			out.Gaps, out.Count, out.ViewDigest = p.Gaps, p.Count, p.ViewDigest
			for _, gap := range out.Gaps {
				if gap == nil {
					return sourcePage{}, ports.ErrStateCorrupt
				}
				bind(gap, src.ID)
			}
		}
		for _, item := range p.Items {
			id, _ := item["task_id"].(string)
			if !contract.ValidID(id, "task") {
				return sourcePage{}, ports.ErrStateCorrupt
			}
			bind(item, src.ID)
		}
		out.Items = append(out.Items, p.Items...)
		if out.ViewDigest != p.ViewDigest || out.Count != p.Count || p.More && (len(p.Items) == 0 || len(out.Items) >= p.Count) || !p.More && len(out.Items) != p.Count {
			return sourcePage{}, ports.ErrStaleRequest
		}
		if !p.More {
			return out, ""
		}
		seen[p.Next] = true
		args["cursor"] = p.Next
	}
}

// Bind aggregate continuation to the authorized observations, including
// freshness and gaps. A heartbeat alone must not invalidate the continuation.
func actionPage(out document, rows, gaps []document, scope ports.SHA256, views map[string]ports.SHA256, cursor string, limit int, complete bool) envelope.Result {
	digest, err := contract.Digest([]any{scope, views})
	if err != nil {
		return envelope.FromError(err)
	}
	at := func(offset int) string {
		return string(contract.SHA256([]byte(string(digest) + ":" + strconv.Itoa(offset))))
	}
	start := 0
	if cursor != "" {
		for start = 1; start < len(rows) && at(start) != cursor; start++ {
		}
		if start >= len(rows) {
			return failure(ports.ErrStaleRequest)
		}
	}
	end := min(start+limit, len(rows))
	out["items"], out["count"], out["missing_sources"] = rows[start:end], len(rows), gaps
	out["has_more"] = end < len(rows)
	if end < len(rows) && complete {
		out["next_cursor"] = at(end)
	}
	return envelope.OK(out)
}
