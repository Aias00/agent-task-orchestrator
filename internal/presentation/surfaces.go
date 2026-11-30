package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// TaskList projects list pagination with legacy task summary fields.
func (p *Projector) TaskList(list ports.TaskList) map[string]any {
	tasks := make([]map[string]any, 0, len(list.Tasks))
	for _, t := range list.Tasks {
		tasks = append(tasks, p.TaskSummary(t))
	}
	out := map[string]any{"tasks": tasks}
	if list.NextCursor != nil {
		out["next_cursor"] = string(*list.NextCursor)
	}
	if list.HasMore {
		out["has_more"] = true
	}
	return out
}

// TaskSummary matches projections.task_summary legacy fields.
func (p *Projector) TaskSummary(t ports.TaskSummary) map[string]any {
	status := string(t.State)
	out := map[string]any{
		"task_id":    string(t.Task.ID),
		"repo":       string(t.Task.Repository.Alias),
		"status":     status,
		"updated_at": t.Updated.Unix(),
	}
	if t.Blocker != nil {
		out["reason"] = string(*t.Blocker)
	}
	return out
}

// InboxPage projects inbox pagination with legacy row shape.
func (p *Projector) InboxPage(page ports.Page[ports.Question]) map[string]any {
	rows := make([]map[string]any, 0, len(page.Items))
	for _, q := range page.Items {
		rows = append(rows, InboxRow(q))
	}
	out := map[string]any{
		"requests": rows,
		"count":    len(rows),
	}
	if page.NextCursor != nil {
		out["next_cursor"] = *page.NextCursor
	}
	if page.InboxTask != nil {
		out["task_id"] = *page.InboxTask
		unavailable := page.Unavailable
		if unavailable == nil {
			unavailable = []ports.InboxUnavailable{}
		}
		out["unavailable"] = unavailable
	}
	return out
}

// InboxRow maps one authorized question to the historical inbox row.
func InboxRow(q ports.Question) map[string]any {
	out := map[string]any{
		"request_id": string(q.ID),
		"task_id":    string(q.TaskID),
		"kind":       q.Kind,
		"question":   q.Text,
		"reason":     q.Reason,
		"created_at": q.OpenedAt.Unix(),
	}
	if q.Continuation != nil {
		out["continuation"] = *q.Continuation
	}
	if q.Answer != nil {
		out["answer"] = *q.Answer
	}
	return out
}

// Trace projects trace/events with legacy and paginated metadata.
func (p *Projector) Trace(view ports.TraceView) map[string]any {
	events := make([]map[string]any, 0, len(view.Events))
	for _, e := range view.Events {
		events = append(events, map[string]any{
			"id":          e.Ref.ID,
			"task_id":     string(e.Ref.TaskID),
			"kind":        e.Kind,
			"occurred_at": e.OccurredAt.Unix(),
			"detail":      e.Detail,
		})
		if e.Ref.RunID != nil {
			events[len(events)-1]["run_id"] = string(*e.Ref.RunID)
		}
	}
	out := map[string]any{"events": events}
	if view.RunID != nil && view.Execution != nil {
		out["execution_evidence"] = ExecutionEvidence(*view.RunID, view.Execution.Inputs, view.Execution.Handoff)
	}
	if view.Paginated {
		out["paginated"] = true
		if view.NextCursor != nil {
			out["next_cursor"] = *view.NextCursor
		}
		if view.HasMore {
			out["has_more"] = true
		}
	}
	return out
}

// Diff projects authorized diff metadata.
func (p *Projector) Diff(view ports.DiffView, taskID ports.TaskID) map[string]any {
	out := map[string]any{
		"task_id":   string(taskID),
		"base":      string(view.Base),
		"truncated": view.Truncated,
	}
	if len(view.Files) > 0 {
		files := make([]map[string]any, 0, len(view.Files))
		for _, f := range view.Files {
			row := map[string]any{"path": f.Path, "status": f.Status}
			if f.Added != nil {
				row["added"] = *f.Added
			}
			if f.Deleted != nil {
				row["deleted"] = *f.Deleted
			}
			files = append(files, row)
		}
		out["files"] = files
	}
	if len(view.Patch) > 0 {
		out["patch_bytes"] = len(view.Patch)
	}
	return out
}

// InputList projects material pagination.
func (p *Projector) InputList(view ports.InputListView) map[string]any {
	items := make([]map[string]any, 0, len(view.Items))
	for _, r := range view.Items {
		row := map[string]any{
			"id":        r.ID,
			"revision":  int64(r.Revision),
			"actor":     string(r.Actor),
			"origin":    string(r.Origin),
			"text":      r.Text,
			"digest":    string(r.Digest),
			"timestamp": r.At.Unix(),
		}
		if r.SourceRef != nil {
			row["source_ref"] = r.SourceRef
		}
		items = append(items, row)
	}
	out := map[string]any{
		"task_id":         string(view.TaskID),
		"stored_revision": int64(view.StoredRevision),
		"inputs":          items,
	}
	if view.NextCursor != nil {
		out["next_cursor"] = *view.NextCursor
	}
	if view.HasMore {
		out["has_more"] = true
	}
	return out
}

// Reviews forwards section-specific items with paging metadata.
func (p *Projector) Reviews(page ports.ReviewPage) map[string]any {
	return map[string]any{
		"section":     string(page.Section),
		"items":       page.Items,
		"next_cursor": page.NextCursor,
		"has_more":    page.HasMore,
	}
}

// Evidence routes one authorized evidence section, preserving additive fields in Document.
func (p *Projector) Evidence(view ports.EvidenceView) map[string]any {
	out := map[string]any{
		"task_id": string(view.Target.ID),
		"section": string(view.Section),
	}
	if len(view.Document) > 0 {
		out["document"] = view.Document
	}
	switch view.Section {
	case ports.EvidenceRuntime, ports.EvidenceUsage, ports.EvidenceIncidents:
		out["projection"] = "sanitized"
	case ports.EvidenceTrace:
		out["binding"] = "task_scoped"
	}
	return out
}

// Binding projects agent binding discovery.
func (p *Projector) Binding(b ports.AgentBinding) map[string]any {
	out := map[string]any{
		"task_id": string(b.TaskID),
		"worker": map[string]any{
			"kind":      string(b.Worker.Kind),
			"transport": string(b.Worker.Transport),
		},
		"origin": map[string]any{"kind": b.Origin.Kind},
	}
	if b.Worker.Model != nil {
		out["worker"].(map[string]any)["model"] = *b.Worker.Model
	}
	if b.Reviewer != nil {
		out["reviewer"] = map[string]any{"kind": string(b.Reviewer.Agent.Kind)}
	}
	return out
}
