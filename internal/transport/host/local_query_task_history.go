package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) historyReceipt(ctx context.Context, c ports.Caller, r *ports.TaskHistoryReceipt) (*ports.TaskHistoryReceipt, error) {
	if r == nil {
		return nil, nil
	}
	if r.By != "" {
		if err := q.authorize(ctx, c, ports.OpStatus, &ports.TaskTarget{TaskID: r.By}, nil); err != nil {
			switch contract.PublicError(err).Code {
			case ports.ErrForbidden, ports.ErrNotFound:
				return nil, nil
			default:
				return nil, err
			}
		}
	}
	if c != auth.LocalCaller() {
		public := *r
		public.Reason = ""
		return &public, nil
	}
	return r, nil
}

type historyReader interface {
	TaskHistorySummary(context.Context, ports.TaskID, *ports.TaskID) (*ports.TaskHistorySummary, error)
	TaskHistoryReceipts(context.Context, ports.TaskID, *int64, int) ([]ports.TaskHistoryReceipt, error)
}

func (q *LocalQueries) historyStore() historyReader {
	if q.enrolledHistory != nil {
		return q.enrolledHistory
	}
	if q.Store != nil && (q.App == nil || !q.App.NodeStore) {
		return q.Store
	}
	return nil
}

func (q *LocalQueries) historySummary(ctx context.Context, c ports.Caller, b ports.TaskBinding) (*ports.TaskHistorySummary, error) {
	store := q.historyStore()
	if store == nil {
		return nil, nil
	}
	parent := b.ParentID
	if parent != nil {
		if err := q.authorize(ctx, c, ports.OpStatus, &ports.TaskTarget{TaskID: *parent}, nil); err != nil {
			switch contract.PublicError(err).Code {
			case ports.ErrForbidden, ports.ErrNotFound:
				parent = nil
			default:
				return nil, err
			}
		}
	}
	h, err := store.TaskHistorySummary(ctx, b.ID, parent)
	if err != nil || h == nil {
		return h, err
	}
	for _, receipt := range []**ports.TaskHistoryReceipt{&h.Intent, &h.Visibility, &h.Retirement} {
		*receipt, err = q.historyReceipt(ctx, c, *receipt)
		if err != nil {
			return nil, err
		}
	}
	if h.Intent == nil && h.Visibility == nil && h.Retirement == nil && !h.Archived {
		return nil, nil
	}
	return h, nil
}

func (q *LocalQueries) TaskHistory(ctx context.Context, c ports.Caller, id ports.TaskID, page ports.InputPage) (ports.TaskHistoryPage, error) {
	out := ports.TaskHistoryPage{Receipts: []ports.TaskHistoryReceipt{}}
	if err := q.authorize(ctx, c, ports.OpStatus, &ports.TaskTarget{TaskID: id}, nil); err != nil {
		return out, err
	}
	store := q.historyStore()
	if store == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	limit := 50
	if page.Limit != nil {
		limit = *page.Limit
	}
	if limit < 1 || limit > 100 || page.Cursor != nil && *page.Cursor <= 0 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	cursor := page.Cursor
	for {
		rows, err := store.TaskHistoryReceipts(ctx, id, cursor, 100)
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			public, err := q.historyReceipt(ctx, c, &r)
			if err != nil {
				return out, err
			}
			if public == nil {
				continue
			}
			if len(out.Receipts) == limit {
				out.NextCursor = &out.Receipts[limit-1].ID
				return out, nil
			}
			out.Receipts = append(out.Receipts, *public)
		}
		if len(rows) < 100 {
			return out, nil
		}
		cursor = &rows[len(rows)-1].ID
	}
}
