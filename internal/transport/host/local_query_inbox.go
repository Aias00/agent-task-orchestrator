package host

import (
	"context"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (q *LocalQueries) Inbox(ctx context.Context, c ports.Caller, req ports.InboxRequest) (ports.Page[ports.Question], error) {
	if req.Target == nil && ctx.Value(taskAuthorityOnly{}) == true {
		app := *q.App
		app.GlobalInboxQuestions = func(ctx context.Context) ([]ports.Question, error) {
			return q.authorityQuestions(ctx, c)
		}
		return app.Inbox(ctx, c, req)
	}
	if req.Target == nil {
		return q.App.Inbox(ctx, c, req)
	}
	_, p, child, err := q.readTarget(ctx, c, ports.OpInbox, *req.Target, "")
	if err != nil {
		return ports.Page[ports.Question]{}, err
	}
	if p == nil {
		return q.App.Inbox(ctx, c, req)
	}
	if req.CurrentOnly && child == nil {
		return ports.Page[ports.Question]{}, contract.Error(ports.ErrParentTaskControl, nil)
	}
	members := append(slices.Clone(p.Children), p.Final)
	if child != nil {
		members = []ports.ChildSnapshot{*child}
	}
	if req.CurrentOnly && (p.Stop ||
		slices.Contains([]ports.TaskState{"completed", "notifying", "stopped", "cancelled"}, p.Status) ||
		child != nil && slices.Contains([]string{"stopped", "cancelled", "passed", "awaiting_acceptance", "invalidating", "invalidated", "resetting"}, child.State)) {
		members = nil
	}
	return q.inbox(ctx, req.Target.TaskID, members, req.Page)
}

// Apply the same target visibility as status before counting or slicing.
// A retained execution row can outlive the node journal.
func (q *LocalQueries) authorityQuestions(ctx context.Context, c ports.Caller) ([]ports.Question, error) {
	var rows []ports.Question
	var err error
	if q.App.GlobalInboxQuestions != nil {
		rows, err = q.App.GlobalInboxQuestions(ctx)
	} else {
		open := "open"
		rows, err = q.Store.Questions(ctx, nil, &open)
	}
	if err != nil {
		return nil, err
	}
	visible := rows[:0]
	for _, row := range rows {
		err := q.authorize(ctx, c, ports.OpInbox, &ports.TaskTarget{TaskID: row.TaskID}, nil)
		if ports.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		visible = append(visible, row)
	}
	return visible, nil
}

func (q *LocalQueries) InputList(ctx context.Context, c ports.Caller, req ports.InputListRequest) (ports.InputListView, error) {
	if q.Parent != nil {
		scope, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpInputList, Task: &req.Target})
		if err != nil {
			return ports.InputListView{}, err
		}
		if scope.Task != nil && scope.Task.Kind != ports.StandaloneTask {
			return q.Parent.InputList(ctx, c, req)
		}
	}
	return q.App.InputList(ctx, c, req)
}

func (q *LocalQueries) Receipts(ctx context.Context, c ports.Caller, req ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	if q.Parent != nil {
		return q.Parent.Service.Receipts(ctx, c, req)
	}
	return ports.ReceiptsView{}, contract.Error(ports.ErrParentTaskControl, &req.ParentID)
}

func (q *LocalQueries) inbox(ctx context.Context, target ports.TaskID, members []ports.ChildSnapshot, page ports.InputPage) (ports.Page[ports.Question], error) {
	var out ports.Page[ports.Question]
	open := "open"
	items := []ports.Question{}
	for _, member := range members {
		if member.RunID == nil && member.Task.ParentID != nil {
			continue
		}
		rows, err := q.Store.Questions(ctx, &member.Task.ID, &open)
		if err != nil {
			return out, err
		}
		for _, question := range rows {
			if record.Equal(question.RunID, member.RunID) {
				items = append(items, question)
			}
		}
	}
	slices.SortFunc(items, func(a, b ports.Question) int {
		if c := a.OpenedAt.Compare(b.OpenedAt); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	cursor, limit := int64(0), 100
	total := int64(len(items))
	out.InboxTask, out.InboxTotal = &target, &total
	if page.Cursor != nil {
		cursor = *page.Cursor
	}
	if page.Limit != nil {
		limit = *page.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	start := min(int64(len(items)), cursor)
	end := min(int64(len(items)), start+int64(limit))
	out.Items = items[start:end]
	if end < int64(len(items)) {
		out.NextCursor, out.HasMore = &end, true
	}
	return out, nil
}
