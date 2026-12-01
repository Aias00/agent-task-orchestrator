package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (q *LocalQueries) timelineTrace(ctx context.Context, c ports.Caller, binding ports.TaskBinding, local ports.TaskID, req ports.TraceRequest) (ports.TraceView, error) {
	view, err := q.Store.RunTimeline(ctx, c, binding, local, req.Timeline, req.Cursor, req.Limit)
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
	view, err := q.Store.RunTimeline(ctx, c, binding, local, req.Timeline, start, req.Limit)
	return ports.EvidenceView{Target: binding, Section: ports.EvidenceTrace, Timeline: &view}, err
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
