package cluster

import (
	"context"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s Service) InputList(ctx context.Context, c ports.Caller, q ports.InputListRequest) (ports.InputListView, error) {
	b, p, _, err := s.target(ctx, c, ports.OpInputList, q.Target, "")
	if err != nil {
		return ports.InputListView{}, err
	}
	var rows []ports.InputRecord
	if p == nil {
		rows, err = s.Authority.ClusterInputs(ctx, b.ID)
	} else {
		rows, err = s.Authority.ReadParentInputs(ctx, b)
	}
	if err != nil {
		return ports.InputListView{}, err
	}
	return task.InputPage(b.ID, rows, q.Page)
}

func (s Service) Receipts(ctx context.Context, c ports.Caller, q ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	return (parent.Service{Authority: s.Authority, Auth: s.Auth}).Receipts(ctx, c, q)
}

func closedStandaloneInbox(row ports.ClusterTask) bool {
	return row.Desired == "stop" || slices.Contains([]ports.TaskState{"completed", "stopped", "cancelled", "awaiting_acceptance"}, row.Status)
}

func closedParentInbox(p ports.ParentSnapshot, ch ports.ChildSnapshot) bool {
	if p.Stop || slices.Contains([]ports.TaskState{"completed", "notifying", "stopped", "cancelled"}, p.Status) {
		return true
	}
	return slices.Contains([]string{"stopped", "cancelled", "passed", "awaiting_acceptance", "invalidating", "invalidated", "resetting"}, ch.State)
}

func validInboxPage(page ports.InputPage) error {
	cursor, limit := int64(0), 100
	if page.Cursor != nil {
		cursor = *page.Cursor
	}
	if page.Limit != nil {
		limit = *page.Limit
	}
	if cursor < 0 || limit < 1 || limit > 100 {
		return contract.Error(ports.ErrUsage, nil)
	}
	return nil
}

func emptyInboxPage(id ports.TaskID) ports.Page[ports.Question] {
	total := int64(0)
	return ports.Page[ports.Question]{Items: []ports.Question{}, InboxTask: &id, InboxTotal: &total}
}

// An inbox row and its decision must describe the same question before
// translating a replica ID. Older nodes may omit the occurrence entirely.
func publicInboxQuestion(q ports.Question, local, public ports.TaskID, generation *ports.Generation) (ports.Question, error) {
	if q.TaskID != local && q.TaskID != public {
		return ports.Question{}, contract.Error(ports.ErrNodeProtocolError, nil)
	}
	if q.Occurrence != nil {
		o := task.PublicActionOccurrence(q.Occurrence, local, public)
		if o == nil || o.Kind != ports.CommandAnswer || o.QuestionID != q.ID ||
			!record.Equal(o.RunID, q.RunID) || !record.Equal(o.Generation, generation) {
			return ports.Question{}, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		q.Occurrence = o
	}
	q.TaskID = public
	return q, nil
}

func (s Service) Inbox(ctx context.Context, c ports.Caller, q ports.InboxRequest) (ports.Page[ports.Question], error) {
	var out ports.Page[ports.Question]
	if q.Target == nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	binding, p, ch, err := s.target(ctx, c, ports.OpInbox, *q.Target, "")
	if err != nil {
		return out, err
	}
	if q.CurrentOnly && p != nil && ch == nil {
		return out, contract.Error(ports.ErrParentTaskControl, nil)
	}
	if p == nil || q.CurrentOnly && ch != nil {
		var expectedRun *ports.RunID
		if q.CurrentOnly {
			if err := validInboxPage(q.Page); err != nil {
				return out, err
			}
			if ch != nil {
				if closedParentInbox(*p, *ch) || ch.RunID == nil {
					return emptyInboxPage(binding.ID), nil
				}
				expectedRun = ch.RunID
			} else {
				row, err := s.Authority.ClusterTask(ctx, binding.ID)
				if err != nil {
					return out, err
				}
				if closedStandaloneInbox(row) {
					return emptyInboxPage(binding.ID), nil
				}
				expectedRun = snapshotRunID(row)
			}
		}
		data, err := s.readBound(ctx, binding, p, ch, ports.NodeEvidenceRequest{Operation: ports.OpInbox, Inbox: &q})
		if err != nil {
			return out, err
		}
		if data.Inbox == nil {
			return out, contract.Error(ports.ErrNodeProtocolError, nil)
		}
		if q.CurrentOnly {
			filtered := make([]ports.Question, 0, len(data.Inbox.Items))
			dropped := false
			for _, question := range data.Inbox.Items {
				if question.TaskID != binding.ID {
					return out, contract.Error(ports.ErrNodeProtocolError, nil)
				}
				if !record.Equal(question.RunID, expectedRun) {
					dropped = true
					continue
				}
				if ch != nil {
					question, err = publicInboxQuestion(question, ch.Task.ID, binding.ID, &ch.Generation)
					if err != nil {
						return out, err
					}
				}
				filtered = append(filtered, question)
			}
			if dropped {
				if len(filtered) == 0 {
					return emptyInboxPage(binding.ID), nil
				}
				data.Inbox.Items = filtered
				total := int64(len(filtered))
				data.Inbox.InboxTotal = &total
				data.Inbox.NextCursor = nil
			}
		}
		data.Inbox.InboxTask = &binding.ID
		return *data.Inbox, nil
	}
	out.InboxTask = &q.Target.TaskID
	members := append(slices.Clone(p.Children), p.Final)
	if ch != nil {
		members = []ports.ChildSnapshot{*ch}
	}
	var rows []ports.Question
	var limit int = 100
	var cursor int64
	if q.Page.Limit != nil {
		limit = *q.Page.Limit
	}
	if q.Page.Cursor != nil {
		cursor = *q.Page.Cursor
	}
	if limit < 1 || limit > 100 || cursor < 0 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	for _, member := range members {
		if member.RunID == nil {
			continue
		}
		t := ports.TaskTarget{TaskID: p.Task.ID, ChildTaskID: &member.Task.ID}
		r := ports.InboxRequest{Target: &t}
		var memberRows []ports.Question
		for {
			data, err := s.read(ctx, c, t, "", ports.NodeEvidenceRequest{Operation: ports.OpInbox, Inbox: &r})
			if err != nil {
				code := errorCode(err)
				switch code {
				case ports.ErrNodeUnavailable, ports.ErrNodeTimeout, ports.ErrNodeProtocolError, ports.ErrNodeIdentityMismatch, ports.ErrNodeAuthRequired, ports.ErrUnsupportedVersion:
					node, _ := site(*p, member.Task.ChildName, false)
					out.Unavailable = append(out.Unavailable, ports.InboxUnavailable{Task: member.Task.ID, Node: node, Code: code})
					memberRows = nil
				default:
					return out, err
				}
				break
			}
			if data.Inbox == nil {
				return out, contract.Error(ports.ErrNodeProtocolError, nil)
			}
			for _, question := range data.Inbox.Items {
				if question.TaskID == member.Task.ID && record.Equal(question.RunID, member.RunID) {
					question, err = publicInboxQuestion(question, member.Task.ID, member.Task.ID, &member.Generation)
					if err != nil {
						return out, err
					}
					memberRows = append(memberRows, question)
				}
			}
			if !data.Inbox.HasMore {
				break
			}
			next := data.Inbox.NextCursor
			if next == nil || r.Page.Cursor != nil && *next <= *r.Page.Cursor {
				return out, contract.Error(ports.ErrNodeProtocolError, nil)
			}
			r.Page.Cursor = next
		}
		rows = append(rows, memberRows...)
	}
	slices.SortFunc(rows, func(a, b ports.Question) int {
		if n := b.OpenedAt.Compare(a.OpenedAt); n != 0 {
			return n
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	if cursor > int64(len(rows)) {
		return out, contract.Error(ports.ErrStaleRequest, nil)
	}
	total := int64(len(rows))
	if len(out.Unavailable) == 0 {
		out.InboxTotal = &total
	}
	end := min(cursor+int64(limit), total)
	out.Items, out.HasMore = rows[cursor:end], end < total
	if out.HasMore {
		out.NextCursor = &end
	}
	return out, nil
}
