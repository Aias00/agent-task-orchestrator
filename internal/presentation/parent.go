package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ParentSnapshot projects parent/final collaboration receipts with shared progress binding.
func (p *Projector) ParentSnapshot(snap *ports.ParentSnapshot) map[string]any {
	if snap == nil {
		return nil
	}
	children := make([]map[string]any, 0, len(snap.Children))
	for _, c := range snap.Children {
		children = append(children, childSnapshot(p, c))
	}
	out := map[string]any{
		"task_id":    string(snap.Task.ID),
		"status":     string(snap.Status),
		"stop":       snap.Stop,
		"epoch":      int64(snap.Epoch),
		"updated_at": snap.Updated.Unix(),
		"children":   children,
		"final":      childSnapshot(p, snap.Final),
	}
	if len(snap.Document) > 0 {
		out["document"] = snap.Document
	}
	return out
}

func childSnapshot(p *Projector, c ports.ChildSnapshot) map[string]any {
	out := map[string]any{
		"name":       c.Task.ChildName,
		"task_id":    string(c.Task.ID),
		"generation": int64(c.Generation),
		"state":      c.State,
	}
	if c.RunID != nil {
		out["run_id"] = string(*c.RunID)
	}
	if c.Observation != nil {
		out["status"] = p.Status(*c.Observation)
	}
	if c.Input.Stored != 0 {
		out["input"] = inputProgress(c.Input)
	}
	if len(c.Document) > 0 {
		out["document"] = c.Document
	}
	return out
}

// ReceiptsPage projects parent collaboration cursors.
func (p *Projector) ReceiptsPage(view ports.ReceiptsView) map[string]any {
	items := make([]map[string]any, 0, len(view.Receipts))
	for _, r := range view.Receipts {
		row := map[string]any{
			"receipt_id": r.ID,
			"kind":       r.Kind,
			"cursor":     r.Cursor,
			"generation": int64(r.Generation),
			"at":         r.At.Unix(),
		}
		if r.ChildID != nil {
			row["child_task_id"] = string(*r.ChildID)
		}
		items = append(items, row)
	}
	out := map[string]any{
		"parent_id": string(view.ParentID),
		"consumer":  view.Consumer,
		"receipts":  items,
	}
	if view.HasMore {
		out["next_cursor"] = view.NextCursor
	}
	if view.HasMore {
		out["has_more"] = true
	}
	return out
}
