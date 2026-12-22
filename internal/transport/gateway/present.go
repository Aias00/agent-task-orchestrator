package gateway

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

func project[T any](p *presentation.Projector, view T, render func(*presentation.Projector, T) map[string]any) any {
	if p == nil {
		return view
	}
	return render(p, view)
}

func (g *Gateway) presentStatus(view ports.StatusView) any {
	return project(g.Backend.Projector, view, (*presentation.Projector).Status)
}

func (g *Gateway) presentList(list ports.TaskList) any {
	return project(g.Backend.Projector, list, (*presentation.Projector).TaskList)
}

func (g *Gateway) presentTrace(view ports.TraceView) any {
	return project(g.Backend.Projector, view, (*presentation.Projector).Trace)
}

func (g *Gateway) presentDiff(view ports.DiffView, taskID ports.TaskID) any {
	return project(g.Backend.Projector, view, func(p *presentation.Projector, view ports.DiffView) map[string]any {
		return p.Diff(view, taskID)
	})
}

func (g *Gateway) presentReviews(page ports.ReviewPage, req ports.ReviewsRequest) any {
	id := req.Target.TaskID
	if req.Target.ChildTaskID != nil {
		id = *req.Target.ChildTaskID
	}
	view := presentation.ReviewDetails(page, req, id)
	view["has_more"] = page.HasMore
	return view
}

func (g *Gateway) presentEvidence(view ports.EvidenceView) any {
	return project(g.Backend.Projector, view, (*presentation.Projector).Evidence)
}

func (g *Gateway) presentInputList(view ports.InputListView) any {
	return project(g.Backend.Projector, view, (*presentation.Projector).InputList)
}

func (g *Gateway) presentInbox(page ports.Page[ports.Question]) any {
	return project(g.Backend.Projector, page, (*presentation.Projector).InboxPage)
}

func (g *Gateway) presentReceipts(view ports.ReceiptsView) any {
	if view.Detail != nil {
		return presentation.ReceiptDetail(view)
	}
	return project(g.Backend.Projector, view, (*presentation.Projector).ReceiptsPage)
}

func (g *Gateway) presentNodes(nodes []ports.NodeObservation) any {
	if p := g.Backend.Projector; p != nil {
		return p.Nodes(nodes)
	}
	return map[string]any{"nodes": nodes}
}

func (g *Gateway) presentBinding(b ports.AgentBinding) any {
	return project(g.Backend.Projector, b, (*presentation.Projector).Binding)
}
