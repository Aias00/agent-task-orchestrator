package cli

import (
	"context"
	"encoding/json"
	"flag"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

func controllerInboxFlagSet(fs *flag.FlagSet, controller *bool) {
	fs.BoolVar(controller, "controller", false, "scan all current pages read-only (--limit sets page size). --parent-task-id ID --consumer KEY also reads receipts from the saved position. Only receipt-ack advances it.")
}

func controllerInboxFlag(args []string) bool {
	return boolFlagEnabled(args, "controller")
}

func boolFlagEnabled(args []string, flagName string) bool {
	var enabled bool
	for _, arg := range args {
		name, value, inline := strings.Cut(arg, "=")
		if name == "--"+flagName || name == "-"+flagName {
			enabled = true
			if inline {
				enabled, _ = strconv.ParseBool(value)
			}
		}
	}
	return enabled
}

// The two streams use different selectors and different cursor types. Always
// start the current snapshot at its head, even for an up-to-date consumer.
func controllerQuery(args map[string]any) (map[string]any, map[string]any, error) {
	actions := maps.Clone(args)
	consumer, requested := actions["consumer"]
	delete(actions, "consumer")
	if _, present := actions["cursor"]; present {
		return nil, nil, contract.Error(ports.ErrUsage, nil)
	}
	if !requested {
		return actions, nil, nil
	}
	parent, _ := actions["parent_task_id"].(string)
	if parent == "" {
		return nil, nil, contract.Error(ports.ErrUsage, nil)
	}
	history := map[string]any{"task_id": parent, "consumer": consumer}
	if limit, ok := actions["limit"]; ok {
		history["limit"] = limit
	}
	return actions, history, nil
}

func localControllerInbox(ctx context.Context, opts Options, registry, selected string, args map[string]any) int {
	if opts.Gateway.Backend.Queries == nil && opts.Host != nil && opts.Host.Gateway != nil {
		opts.Gateway = opts.Host.Gateway
	}
	// An enrolled installation owns native selectors, including migration
	// resolution. In standalone registries let selection open the local reader
	// lazily, so an unavailable local authority can be reported per source.
	native := registry == "" || host.LayoutFromEnv().Embedded()
	if opts.Gateway.Backend.OpenTasks != nil || opts.Gateway.Backend.Queries == nil && native {
		local, err := host.BootstrapControllerReads(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer local.Close()
		opts.Host, opts.Gateway = local, local.Gateway
	}
	if selected != "" {
		args["source"] = selected
	}
	return controllerInbox(ctx, opts, auth.LocalCaller(), args, registry)
}

func controllerInbox(ctx context.Context, opts Options, caller ports.Caller, args map[string]any, registry string) int {
	configured := caller.Authority == ports.ClusterAuthority
	read := *opts.Gateway
	// Resolve a trusted old address once, before splitting the selector into
	// the public action query and the consumer's native receipt stream.
	native, err := read.MigratedTaskLink(ctx, args)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if native != nil {
		args = native
	}
	selected, _ := args["source"].(string)
	delete(args, "source")
	parent, _ := args["parent_task_id"].(string)
	explicit := selected != "" || strings.Contains(parent, ":")
	embedded := !configured && opts.Host != nil && opts.Host.Controller != nil
	if registry != "" && (!embedded || explicit) {
		opts.Gateway = &read
		return controllerSources(ctx, opts, registry, selected, args)
	}
	if explicit {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if embedded {
		caller.Authority = ports.ClusterAuthority
	}
	actions, history, err := controllerQuery(args)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	return emitControllerCatchup(ctx, opts, controllerReader(read, caller), actions, history, configured)
}

func emitControllerCatchup(ctx context.Context, opts Options, reader sources.Reader, actions, history map[string]any, configured bool) int {
	result := controllerCatchup(ctx, reader, actions, history, configured)
	// The snapshot, receipt pages and node evidence form one response. A
	// revoked grant invalidates even pages read before the policy changed.
	if !opts.Gateway.ResponseCurrent(ctx) {
		result = gateway.RevokedResponse(ports.OpActionItems, actions)
	}
	return emit(opts, result)
}

func controllerReader(read gateway.Gateway, caller ports.Caller) sources.Reader {
	read.Backend.Ingress = nil
	return sources.ReadFunc(func(ctx context.Context, op ports.Operation, args map[string]any) envelope.Result {
		if principal, ok := auth.PrincipalFromContext(ctx); ok && !principal.HasScope(op) {
			return envelope.Fail(ports.ErrForbidden, "", nil)
		}
		if op == ports.OpReceipts {
			return controllerReceiptPage(ctx, read, caller, args)
		}
		return read.Call(ctx, caller, op, args)
	})
}

// The public page omits the saved position. Retain that one field from the
// authorized query even when the consumer has already drained the outbox.
type controllerReceiptQuery struct {
	ports.TaskQueries
	acknowledged *int64
}

func (q *controllerReceiptQuery) Receipts(ctx context.Context, c ports.Caller, req ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	view, err := q.TaskQueries.Receipts(ctx, c, req)
	if err == nil {
		q.acknowledged = &view.AcknowledgedCursor
	}
	return view, err
}

func controllerReceiptPage(ctx context.Context, read gateway.Gateway, caller ports.Caller, args map[string]any) envelope.Result {
	if read.Backend.Queries == nil {
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	q := &controllerReceiptQuery{TaskQueries: read.Backend.Queries}
	read.Backend.Queries = q
	res := read.Call(ctx, caller, ports.OpReceipts, args)
	if !res.OK {
		return res
	}
	var page controllerReceiptList
	if json.Unmarshal(res.Data, &page) != nil || q.acknowledged == nil {
		return envelope.Fail(ports.ErrStateCorrupt, "", nil)
	}
	page.Ack = q.acknowledged
	return envelope.OK(page)
}

func controllerSources(ctx context.Context, opts Options, registry, selected string, args map[string]any) int {
	actions, history, err := controllerQuery(args)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	return withSourceReaders(ctx, opts, registry, selected, ports.OpActionItems, actions, true, func(set sources.Set, _ sources.Selection, _ string) int {
		return emitControllerCatchup(ctx, opts, &controllerRegistry{set: set, selected: selected}, actions, history, false)
	})
}

type controllerRegistry struct {
	set      sources.Set
	selected string
}

func (r *controllerRegistry) Read(ctx context.Context, op ports.Operation, args map[string]any) envelope.Result {
	query, err := sources.Select(op, args, r.selected)
	if err != nil {
		return envelope.FromError(err)
	}
	// A partial aggregate deliberately has no cursor. Discard its prefix
	// and restart at the head of the healthy set, with the same selectors.
	// Never apply a continuation from one set of grants to another.
	var unavailable []controllerSourceError
	for {
		res := r.set.Query(ctx, query)
		if op != ports.OpActionItems || !res.OK || args["cursor"] != nil {
			return res
		}
		var page controllerActionPage
		if json.Unmarshal(res.Data, &page) != nil {
			return envelope.Fail(ports.ErrStateCorrupt, "", nil)
		}
		for _, e := range page.Errors {
			if e.Code == ports.ErrStaleRequest {
				return envelope.Fail(ports.ErrStaleRequest, "", nil)
			}
		}
		if !page.HasMore || len(page.Errors) == 0 {
			if len(unavailable) == 0 {
				return res
			}
			page.Errors = append(unavailable, page.Errors...)
			return envelope.OK(page)
		}
		failed := make(map[string]bool, len(page.Errors))
		for _, e := range page.Errors {
			failed[e.Source] = true
		}
		var healthy sources.Set
		for _, src := range r.set {
			if !failed[src.ID] {
				healthy = append(healthy, src)
			}
		}
		if len(healthy) == 0 || len(healthy) >= len(r.set) {
			return envelope.Fail(ports.ErrStaleRequest, "", nil)
		}
		r.set = healthy
		unavailable = append(unavailable, page.Errors...)
	}
}

type controllerSnapshot struct {
	Items          []presentation.ControllerItem `json:"items"`
	MissingSources []presentation.ControllerGap  `json:"missing_sources"`
	SourceErrors   []controllerSourceError       `json:"source_errors,omitempty"`
	Partial        bool                          `json:"partial"`
	ActionPages    int                           `json:"action_item_pages"`
	Receipts       *controllerHistory            `json:"receipts,omitempty"`
}

type controllerSourceError struct {
	Source string                           `json:"task_source"`
	Code   ports.ErrorCode                  `json:"code"`
	Wake   *presentation.ControllerWakeView `json:"controller_wake,omitempty"`
}

type controllerActionPage struct {
	Items          []presentation.ControllerAction `json:"items"`
	MissingSources []presentation.ControllerGap    `json:"missing_sources"`
	Errors         []controllerSourceError         `json:"source_errors"`
	HasMore        bool                            `json:"has_more"`
	Next           string                          `json:"next_cursor"`
	Count          int                             `json:"count"`
}

func controllerCatchup(ctx context.Context, reader sources.Reader, actions, history map[string]any, configured bool) envelope.Result {
	actions = maps.Clone(actions)
	out := controllerSnapshot{MissingSources: []presentation.ControllerGap{}}
	if history != nil {
		var err error
		out.Receipts, err = controllerReceipts(ctx, reader, maps.Clone(history))
		if err != nil {
			return envelope.FromError(err)
		}
		out.Receipts.Inspect = presentation.ControllerStatus(out.Receipts.Source, out.Receipts.Parent, nil, configured)
	}
	if out.Receipts != nil && out.Receipts.Source != "" {
		// Pin a previously unqualified selector to the authorized owner.
		actions["parent_task_id"] = out.Receipts.Source + ":" + string(out.Receipts.Parent)
	}
	var rows []presentation.ControllerAction
	seen := map[string]bool{}
	var count int
	for {
		res := reader.Read(ctx, ports.OpActionItems, actions)
		if !res.OK {
			return res
		}
		var page controllerActionPage
		if json.Unmarshal(res.Data, &page) != nil || page.Items == nil {
			return envelope.Fail(ports.ErrStateCorrupt, "", nil)
		}
		if out.ActionPages == 0 {
			count, out.SourceErrors = page.Count, page.Errors
			out.MissingSources = append(out.MissingSources, page.MissingSources...)
		}
		out.ActionPages++
		rows = append(rows, page.Items...)
		if page.Count != count || len(rows) > count || seen[page.Next] {
			return envelope.Fail(ports.ErrStaleRequest, "", nil)
		}
		if !page.HasMore {
			if len(rows) != count {
				return envelope.Fail(ports.ErrStaleRequest, "", nil)
			}
			break
		}
		if page.Next == "" || len(page.Items) == 0 || len(rows) == count {
			return envelope.Fail(ports.ErrStaleRequest, "", nil)
		}
		seen[page.Next] = true
		actions["cursor"] = page.Next
	}
	out.Partial = len(out.MissingSources) > 0 || len(out.SourceErrors) > 0
	for i := range out.SourceErrors {
		out.SourceErrors[i].Wake = presentation.UnverifiedControllerWake("source_error")
	}
	parent, _ := actions["parent_task_id"].(string)
	if ref, err := sources.ParseRef(parent); err == nil {
		parent = string(ref.Task)
	}
	var root *ports.TaskID
	if parent != "" {
		root = new(ports.TaskID(parent))
	}
	for i := range out.MissingSources {
		gap := &out.MissingSources[i]
		gap.State = "needs_verification"
		gap.Wake = presentation.UnverifiedControllerWake("missing_source")
		gap.Inspect = presentation.ControllerStatus(gap.TaskSource, gap.TaskID, root, configured)
	}
	out.Items = presentation.ControllerItems(rows, out.MissingSources, configured, time.Now())
	if err := verifyControllerQuestions(ctx, reader, &out); err != nil {
		return envelope.FromError(err)
	}
	return envelope.OK(out)
}

// Receipts are a replay window for inspection and an explicit consumer ack.
// No event, including one from the same run, can create an action item.
type controllerHistory struct {
	Inspect            []string     `json:"inspect"`
	Source             string       `json:"task_source,omitempty"`
	Parent             ports.TaskID `json:"parent_task_id"`
	Consumer           string       `json:"consumer"`
	AcknowledgedCursor *int64       `json:"acknowledged_cursor"`
	Pages              int          `json:"pages"`
	Count              int          `json:"count"`
	Last               *receiptRef  `json:"last_observed,omitempty"`
}

type receiptRef struct {
	ID     string `json:"receipt_id"`
	Cursor int64  `json:"cursor"`
}

type controllerReceiptList struct {
	Parent   ports.TaskID `json:"parent_id"`
	Source   string       `json:"task_source,omitempty"`
	Consumer string       `json:"consumer"`
	Ack      *int64       `json:"acknowledged_cursor"`
	Rows     []receiptRef `json:"receipts"`
	More     bool         `json:"has_more"`
	Next     int64        `json:"next_cursor"`
}

func controllerReceipts(ctx context.Context, reader sources.Reader, args map[string]any) (*controllerHistory, error) {
	var out controllerHistory
	for {
		res := reader.Read(ctx, ports.OpReceipts, args)
		if !res.OK {
			return nil, res.Error
		}
		var page controllerReceiptList
		if json.Unmarshal(res.Data, &page) != nil || page.Rows == nil || page.Consumer != args["consumer"] ||
			page.Parent == "" || string(page.Parent) != args["task_id"] && page.Source+":"+string(page.Parent) != args["task_id"] {
			return nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		if out.Pages == 0 {
			out.Parent, out.Consumer, out.Source = page.Parent, page.Consumer, page.Source
			// The public list omits the stored position on an empty page.
			// An empty queue alone cannot distinguish zero from fully consumed.
			if page.Ack != nil {
				out.AcknowledgedCursor = page.Ack
			} else if len(page.Rows) != 0 {
				out.AcknowledgedCursor = new(page.Rows[0].Cursor - 1)
			}
		} else if out.Parent != page.Parent || out.Source != page.Source {
			return nil, contract.Error(ports.ErrBindingChanged, nil)
		}
		if page.Ack != nil && (*page.Ack < 0 || !ports.Equal(page.Ack, out.AcknowledgedCursor)) {
			return nil, contract.Error(ports.ErrStaleRequest, nil)
		}
		out.Pages++
		for _, r := range page.Rows {
			if r.ID == "" || r.Cursor < 1 || out.Last != nil && r.Cursor != out.Last.Cursor+1 ||
				out.Last == nil && out.AcknowledgedCursor != nil && r.Cursor != *out.AcknowledgedCursor+1 {
				return nil, contract.Error(ports.ErrStaleRequest, nil)
			}
			out.Count++
			out.Last = &r
		}
		if !page.More {
			return &out, nil
		}
		if len(page.Rows) == 0 || page.Next != out.Last.Cursor {
			return nil, contract.Error(ports.ErrStaleRequest, nil)
		}
		args["cursor"] = page.Next
	}
}
