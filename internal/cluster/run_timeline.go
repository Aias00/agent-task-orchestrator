package cluster

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func (n *Node) bindRunTimeline(r *ports.NodeEvidenceRequest, b ports.TaskBinding) error {
	options := r.TimelineOptions()
	if options == nil {
		return nil
	}
	if r.TimelinePrincipal == "" {
		return contract.Error(ports.ErrForbidden, nil)
	}
	if r.Operation == ports.OpTrace {
		if err := contract.ValidateTimeline(options, r.Trace.Cursor, r.Trace.Limit); err != nil {
			return err
		}
	} else {
		if r.Evidence.Section == nil || *r.Evidence.Section != ports.EvidenceTrace {
			return contract.Error(ports.ErrUsage, nil)
		}
		var cursor *ports.EventID
		if r.Evidence.Cursor != nil {
			value := ports.EventID(*r.Evidence.Cursor)
			cursor = &value
		}
		if err := contract.ValidateTimeline(options, cursor, r.Evidence.Limit); err != nil {
			return err
		}
	}
	b.Node = &n.Binding
	r.TimelineTask = &b
	return nil
}

func unobservedTimeline(q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	t, options := q.TimelineTask, q.TimelineOptions()
	if t == nil || t.Node == nil {
		return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	if options.EventID != nil {
		return ports.NodeEvidence{}, contract.Error(ports.ErrNotFound, nil)
	}
	return gapTimeline(q, *t, t.Node.Node, &ports.TimelineGap{Reason: "source_unobserved"}, options.PageCursor != nil), nil
}

func gapTimeline(q ports.NodeEvidenceRequest, t ports.TaskBinding, node ports.NodeID, gap *ports.TimelineGap, resync bool) ports.NodeEvidence {
	page := &ports.TimelinePage{Version: ports.TimelineVersion, TaskID: t.ID, RunID: q.TimelineOptions().RunID,
		Generation: t.Generation, Source: node, Events: []ports.TimelineEvent{}, Gap: gap, ResyncRequired: resync}
	if q.Operation == ports.OpTrace {
		return ports.NodeEvidence{Trace: &ports.TraceView{TaskID: t.ID, Timeline: page}}
	}
	return ports.NodeEvidence{Evidence: &ports.EvidenceView{Target: t, Section: ports.EvidenceTrace, Timeline: page}}
}

func offlineTimeline(err error, q ports.NodeEvidenceRequest) bool {
	opts := q.TimelineOptions()
	if opts == nil || opts.EventID != nil {
		return false
	}
	code := errorCode(err)
	return code == ports.ErrNodeUnavailable || code == ports.ErrNodeTimeout
}

func timelineUnavailable(ctx context.Context, inventory func(context.Context) ([]ports.NodeObservation, error), b ports.TaskBinding, node ports.NodeBinding, q ports.NodeEvidenceRequest) ports.NodeEvidence {
	gap := &ports.TimelineGap{Reason: "source_unavailable"}
	if ctx.Err() == nil {
		nodes, _ := inventory(ctx)
		for _, observation := range nodes {
			if observation.Binding == node && observation.ObservedAt != nil {
				at := float64(observation.ObservedAt.UnixNano()) / 1e9
				gap.LastObservedAt = &at
				break
			}
		}
	}
	return gapTimeline(q, b, node.Node, gap, false)
}

func verifyRunTimeline(page *ports.TimelinePage, binding ports.TaskBinding, query *ports.TimelineQuery) error {
	if page == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if page.Version != ports.TimelineVersion || page.TaskID != binding.ID ||
		!record.Equal(page.Generation, binding.Generation) || binding.Node != nil && page.Source != binding.Node.Node ||
		(query.RunID != nil || query.PageCursor == nil) && !record.Equal(page.RunID, query.RunID) {
		return contract.Error(ports.ErrBindingChanged, &binding.ID)
	}
	if page.Gap != nil {
		if len(page.Events) != 0 || page.Event != nil {
			return contract.Error(ports.ErrNodeProtocolError, &binding.ID)
		}
	} else if query.SourceInstance != nil && page.SourceInstance != *query.SourceInstance {
		return contract.Error(ports.ErrBindingChanged, &binding.ID)
	}
	if ref := page.Environment; ref != nil && (page.Gap != nil || page.RunID == nil || ref.RunID != *page.RunID ||
		ref.TaskID != page.TaskID || ref.Section != ports.EvidenceExecution || ref.SourceInstance != page.SourceInstance) {
		return contract.Error(ports.ErrNodeProtocolError, &binding.ID)
	}
	for _, event := range page.Events {
		if !timelineEventMatches(page, query.EventID, event) ||
			len(query.EventKinds) != 0 && !slices.Contains(query.EventKinds, event.Kind) {
			return contract.Error(ports.ErrNodeProtocolError, &binding.ID)
		}
	}
	if page.Event != nil && (query.EventID == nil || !timelineEventMatches(page, query.EventID, *page.Event)) ||
		page.Event == nil && query.EventID != nil && page.Gap == nil {
		return contract.Error(ports.ErrNodeProtocolError, &binding.ID)
	}
	return nil
}

func timelineEventMatches(page *ports.TimelinePage, requested *ports.EventID, event ports.TimelineEvent) bool {
	ref := event.Ref
	return page.SourceInstance != "" && ref.SourceInstance == page.SourceInstance && ref.TaskID == page.TaskID &&
		event.ID > 0 && ref.EventID == event.ID && record.Equal(ref.RunID, event.RunID) &&
		(page.RunID == nil || record.Equal(page.RunID, event.RunID)) && (requested == nil || *requested == event.ID)
}

func (n *Node) legacyMemberTimeline(ctx context.Context, ex ports.ChildExecution, q *ports.TimelineQuery, args map[string]any) (any, error) {
	id := ex.Child.Task.ID
	req := ports.NodeEvidenceRequest{TaskID: id, Operation: ports.OpTrace, TimelinePrincipal: ports.NodeControllerPrincipal,
		Trace: &ports.TraceRequest{Timeline: q}}
	if n, ok := args["cursor"].(int64); ok {
		value := ports.EventID(n)
		req.Trace.Cursor = &value
	}
	if n, ok := args["limit"].(int64); ok {
		value := int(n)
		req.Trace.Limit = &value
	}
	if err := n.bindRunTimeline(&req, ex.Child.Task); err != nil {
		return nil, err
	}
	out, err := n.Parent.Runtime.ReadMemberEvidence(ctx, ex, req)
	if err != nil {
		return nil, err
	}
	if out.Trace == nil || out.Trace.Timeline == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if len(q.EventKinds) != 0 {
		if err := verifyRunTimeline(out.Trace.Timeline, *req.TimelineTask, q); err != nil {
			return nil, err
		}
	}
	doc := presentation.New().TraceForTask(*out.Trace, id)
	doc["parent_task_id"], doc["child_key"] = ex.Parent, ex.Child.Task.ChildName
	return doc, nil
}
