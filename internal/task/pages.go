package task

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const recentTraceLimit = 200

// ReadTrace uses the task binding already authorized by the caller. The rows
// port returns task-scoped events ordered by ID, including across ID gaps.
func ReadTrace(ctx context.Context, rows ports.TaskRows, id ports.TaskID, cursor *ports.EventID, limit *int) (ports.TraceView, error) {
	paginated := cursor != nil || limit != nil
	count := recentTraceLimit
	var after *ports.EventID
	if paginated {
		count = contract.TracePageLimit
		if limit != nil {
			count = *limit
		}
		start := ports.EventID(0)
		if cursor != nil {
			start = *cursor
		}
		if start < 0 || count < 1 || count > contract.TracePageLimit {
			return ports.TraceView{}, contract.Error(ports.ErrUsage, nil)
		}
		after = &start
	}
	fetch := count
	if paginated {
		fetch++
	}
	items, err := rows.Events(ctx, id, after, fetch)
	if err != nil {
		return ports.TraceView{}, err
	}
	last := ports.EventID(0)
	if after != nil {
		last = *after
	}
	for _, event := range items {
		if event.Ref.TaskID != id || event.Ref.ID <= last {
			return ports.TraceView{}, contract.Error(ports.ErrStateCorrupt, &id)
		}
		last = event.Ref.ID
	}
	if len(items) > fetch {
		return ports.TraceView{}, contract.Error(ports.ErrStateCorrupt, &id)
	}
	view := ports.TraceView{TaskID: id, Paginated: paginated, Events: items}
	if items == nil {
		view.Events = []ports.Event{}
	}
	if paginated && len(items) > count {
		next := items[count-1].Ref.ID
		view.Events, view.NextCursor, view.HasMore = items[:count], &next, true
	}
	return view, nil
}

func InputPage(id ports.TaskID, records []ports.InputRecord, page ports.InputPage) (ports.InputListView, error) {
	var cursor int64
	limit := 20
	if page.Cursor != nil {
		cursor = *page.Cursor
	}
	if page.Limit != nil {
		limit = *page.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return ports.InputListView{}, contract.Error(ports.ErrUsage, nil)
	}
	end := int64(len(records))
	view := ports.InputListView{TaskID: id, StoredRevision: ports.Revision(end)}
	if cursor >= end {
		view.Items = []ports.InputRecord{}
		return view, nil
	}
	stop := min(end, cursor+int64(limit))
	view.Items = slices.Clone(records[cursor:stop])
	if stop < end {
		view.NextCursor, view.HasMore = &stop, true
	}
	return view, nil
}
