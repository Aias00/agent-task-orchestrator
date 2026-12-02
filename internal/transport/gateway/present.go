package gateway

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

func (g *Gateway) projector() *presentation.Projector {
	return g.Backend.Projector
}

func (g *Gateway) presentStatus(view ports.StatusView) any {
	if p := g.projector(); p != nil {
		return p.Status(view)
	}
	return view
}

func (g *Gateway) presentList(list ports.TaskList) any {
	if p := g.projector(); p != nil {
		return p.TaskList(list)
	}
	return list
}

func (g *Gateway) presentTrace(view ports.TraceView) any {
	if p := g.projector(); p != nil {
		return p.Trace(view)
	}
	return view
}

func (g *Gateway) presentDiff(view ports.DiffView, taskID ports.TaskID) any {
	if p := g.projector(); p != nil {
		return p.Diff(view, taskID)
	}
	return view
}

func (g *Gateway) presentReviews(page ports.ReviewPage, req ports.ReviewsRequest) any {
	id := req.Target.TaskID
	if req.Target.ChildTaskID != nil {
		id = *req.Target.ChildTaskID
	}
	view := presentation.LegacyNodeReviews(page, req, id)
	view["has_more"] = page.HasMore
	return view
}

func (g *Gateway) presentEvidence(view ports.EvidenceView) any {
	if p := g.projector(); p != nil {
		return p.Evidence(view)
	}
	return view
}

func (g *Gateway) presentInputList(view ports.InputListView) any {
	if p := g.projector(); p != nil {
		return p.InputList(view)
	}
	return view
}

func (g *Gateway) presentInbox(page ports.Page[ports.Question]) any {
	if p := g.projector(); p != nil {
		return p.InboxPage(page)
	}
	return page
}

func (g *Gateway) presentReceipts(view ports.ReceiptsView) any {
	if view.Detail != nil {
		return presentation.ReceiptDetail(view)
	}
	if p := g.projector(); p != nil {
		return p.ReceiptsPage(view)
	}
	return view
}

func (g *Gateway) presentNodes(nodes []ports.NodeObservation) any {
	if p := g.projector(); p != nil {
		return p.Nodes(nodes)
	}
	return map[string]any{"nodes": nodes}
}

func (g *Gateway) presentBinding(b ports.AgentBinding) any {
	if p := g.projector(); p != nil {
		return p.Binding(b)
	}
	return b
}
