package host

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// traceWithoutParentHistory projects the empty DAG page on ledgers that
// predate lifecycle recording.
type traceWithoutParentHistory struct{ *LocalQueries }

func (q traceWithoutParentHistory) Lifecycle(ctx context.Context, c ports.Caller, req ports.LifecycleRequest) (ports.LifecycleView, error) {
	switch req.Source {
	case "":
		req.Source = "runtime"
	case "dag":
		// The ingress source builds the same local view without paging
		// runtime or DAG events. CLI ingress lookup uses the original source.
		req.Source = "ingress"
	default:
		return q.LocalQueries.Lifecycle(ctx, c, req)
	}
	view, err := q.LocalQueries.Lifecycle(ctx, c, req)
	if err == nil && view.Kind != ports.StandaloneTask {
		view.Sources["dag"] = ports.LifecyclePage{Entries: []ports.LifecycleEntry{}}
	}
	return view, err
}

func (q *LocalQueries) timelineTrace(ctx context.Context, c ports.Caller, binding ports.TaskBinding, local ports.TaskID, req ports.TraceRequest) (ports.TraceView, error) {
	view, err := q.publicRunTimeline(ctx, c, binding, local, req.Timeline, req.Cursor, req.Limit)
	return ports.TraceView{TaskID: binding.ID, Timeline: &view}, err
}

func (q *LocalQueries) timelineEvidence(ctx context.Context, c ports.Caller, binding ports.TaskBinding, local ports.TaskID, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	if req.Section == nil || *req.Section != ports.EvidenceTrace {
		return ports.EvidenceView{}, contract.Error(ports.ErrUsage, nil)
	}
	var start *ports.EventID
	if req.Cursor != nil {
		id := ports.EventID(*req.Cursor)
		start = &id
	}
	view, err := q.publicRunTimeline(ctx, c, binding, local, req.Timeline, start, req.Limit)
	return ports.EvidenceView{Target: binding, Section: ports.EvidenceTrace, Timeline: &view}, err
}

func (q *LocalQueries) publicRunTimeline(ctx context.Context, c ports.Caller, binding ports.TaskBinding, local ports.TaskID, options *ports.TimelineQuery, cursor *ports.EventID, limit *int) (ports.TimelinePage, error) {
	view, err := q.Store.RunTimeline(ctx, c, binding, local, options, cursor, limit)
	if err != nil {
		return view, err
	}
	for i := range view.Events {
		event := &view.Events[i]
		if len(options.EventKinds) != 0 && !slices.Contains(options.EventKinds, event.Kind) {
			return ports.TimelinePage{}, contract.Error(ports.ErrStateCorrupt, nil)
		}
		if !q.allowsWorkerBlocker(event.WorkerBlocker) {
			event.WorkerBlocker = nil
		}
	}
	if view.Event != nil && !q.allowsWorkerBlocker(view.Event.WorkerBlocker) {
		view.Event.WorkerBlocker = nil
	}
	return view, nil
}

// Historical events can predate the write-side credential check. Re-encode
// the decoded details so JSON escapes cannot hide configured secret values.
func (q *LocalQueries) allowsWorkerBlocker(receipt *ports.WorkerBlockerReceipt) bool {
	if receipt == nil {
		return false
	}
	raw, err := json.Marshal(receipt.Details)
	return err == nil && !q.RejectWorkerBlockerDetails(raw)
}

// RejectWorkerBlockerDetails uses the local material guard, including the
// current credential history when the listener supports reload.
func (q *LocalQueries) RejectWorkerBlockerDetails(raw ports.JSONDocument) bool {
	guard := q.MaterialGuard()
	return guard == nil || guard(raw)
}

func (q *LocalQueries) MaterialGuard() func([]byte) bool {
	if q.App == nil {
		return nil
	}
	return q.App.RejectMaterial
}

func (h *RuntimeHost) readTimeline(ctx context.Context, local ports.TaskID, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	caller := ports.Caller{Principal: req.TimelinePrincipal, Authority: ports.ClusterAuthority}
	if req.TimelineTask == nil || caller.Principal == "" {
		return ports.NodeEvidence{}, contract.Error(ports.ErrForbidden, nil)
	}
	switch req.Operation {
	case ports.OpTrace:
		view, err := h.Queries.timelineTrace(ctx, caller, *req.TimelineTask, local, *req.Trace)
		return ports.NodeEvidence{Trace: &view}, err
	case ports.OpEvidence:
		view, err := h.Queries.timelineEvidence(ctx, caller, *req.TimelineTask, local, *req.Evidence)
		return ports.NodeEvidence{Evidence: &view}, err
	default:
		return ports.NodeEvidence{}, contract.Error(ports.ErrUsage, nil)
	}
}
