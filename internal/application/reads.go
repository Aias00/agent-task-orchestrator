package application

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// InputList and Inbox are local read use cases. The shared projection and
// transport layers delegate local standalone material and question reads here.
func (a *Local) InputList(ctx context.Context, c ports.Caller, req ports.InputListRequest) (ports.InputListView, error) {
	call, cancel := rpc(ctx)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpInputList, req.Target)
	if err != nil {
		return ports.InputListView{}, err
	}
	if other != nil {
		return ports.InputListView{}, api(ports.ErrTaskControlUnsupported)
	}
	rows, err := a.Material.StoredInputs(call, t.Summary.Task.ID)
	if err != nil {
		return ports.InputListView{}, err
	}
	return task.InputPage(t.Summary.Task.ID, rows, req.Page)
}

func (a *Local) Inbox(ctx context.Context, c ports.Caller, req ports.InboxRequest) (ports.Page[ports.Question], error) {
	var page ports.Page[ports.Question]
	call, cancel := rpc(ctx)
	defer cancel()
	var id *ports.TaskID
	var currentRun *ports.RunID
	var closed bool
	if req.Target == nil {
		if req.CurrentOnly || !trustedLocal(c) || a.NodeStore {
			return page, api(ports.ErrForbidden)
		}
		if _, err := a.authorize(call, c, ports.OpInbox, nil, nil, nil); err != nil {
			return page, err
		}
	} else {
		t, other, err := a.selectTask(call, c, ports.OpInbox, *req.Target)
		if err != nil {
			return page, err
		}
		if other != nil {
			return page, api(ports.ErrTaskControlUnsupported)
		}
		id = &t.Summary.Task.ID
		if req.CurrentOnly {
			closed = t.Stop || slices.Contains([]ports.TaskState{"completed", "stopped", "cancelled", "awaiting_acceptance"}, t.Summary.State)
			currentRun, err = a.Rows.ActiveRunID(call, *id)
			if err != nil {
				return page, err
			}
		}
	}
	var cursor int64
	limit := 100
	if req.Page.Cursor != nil {
		cursor = *req.Page.Cursor
	}
	if req.Page.Limit != nil {
		limit = *req.Page.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return page, api(ports.ErrUsage)
	}
	open := "open"
	var rows []ports.Question
	var err error
	switch {
	case closed:
	case id == nil && a.GlobalInboxQuestions != nil:
		rows, err = a.GlobalInboxQuestions(call)
	default:
		rows, err = a.Rows.Questions(call, id, &open)
	}
	if err != nil {
		return page, err
	}
	if req.CurrentOnly {
		rows = slices.DeleteFunc(rows, func(q ports.Question) bool { return !record.Equal(q.RunID, currentRun) })
	}
	total := int64(len(rows))
	page.InboxTotal, page.InboxTask = &total, id
	if cursor >= total {
		page.Items = []ports.Question{}
		return page, nil
	}
	end := min(total, cursor+int64(limit))
	page.Items = slices.Clone(rows[cursor:end])
	if end < total {
		page.NextCursor, page.HasMore = &end, true
	}
	return page, nil
}
