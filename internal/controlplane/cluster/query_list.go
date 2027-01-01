package cluster

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func (s Service) List(ctx context.Context, c ports.Caller, q ports.ListRequest) (ports.TaskList, error) {
	out := ports.TaskList{Authority: ports.ClusterAuthority}
	if _, err := s.authorize(ctx, c, ports.OpList, nil, q.Repo, q.Node); err != nil {
		return out, err
	}
	limit := 100
	if q.Limit != nil {
		limit = *q.Limit
	}
	if !task.ValidHistoryView(q.HistoryView) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if s.ReadHistory == nil && q.HistoryView != ports.HistoryDefault {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if q.LocalRepoPath != nil || limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if q.Cursor != nil {
		if err := contract.RequireID(string(*q.Cursor), "task"); err != nil {
			return out, err
		}
	}
	if q.ViewBinding != "" {
		// Even an empty page may be a successful, row-filtered read.
		// Bind its visibility independently of cursor, limit and task state.
		if grants, ok := s.Auth.(Grants); ok {
			grant, err := grants.principalGrant(ctx, c.Principal)
			if err != nil {
				return out, err
			}
			mac := hmac.New(sha256.New, []byte(q.ViewBinding))
			if err := json.NewEncoder(mac).Encode([]any{"ato-cluster-list-v1", c, grant, q.Repo, q.Node, q.ParentTaskID}); err != nil {
				return out, err
			}
			out.ViewDigest = ports.SHA256(hex.EncodeToString(mac.Sum(nil)))
		}
	}
	var rows []ports.TaskSummary
	match := func(t ports.TaskBinding, n *ports.NodeID) bool {
		if q.LocalRepository != nil && (n == nil || q.Node == nil || *n != *q.Node ||
			t.Repository.Root != q.LocalRepository.Root || t.Repository.Key != q.LocalRepository.Key) {
			return false
		}
		return (q.Cursor == nil || t.ID > *q.Cursor) && (q.Repo == nil || t.Repository.Alias == *q.Repo) && (q.Node == nil || n != nil && *n == *q.Node)
	}
	// Apply archive visibility before computing the public cursor. A full
	// page may contain only hidden rows, even for an authorized caller.
	appendRow := func(row ports.TaskSummary) error {
		if s.ReadHistory != nil {
			history, err := s.ReadHistory(ctx, c, row.Task)
			if err != nil {
				return err
			}
			row.History = history
		}
		if task.MatchesHistoryView(row, q.HistoryView) {
			rows = append(rows, row)
		}
		return nil
	}
	appendMembers := func(p ports.ParentSnapshot) error {
		for _, ch := range append(slices.Clone(p.Children), p.Final) {
			node, err := site(p, ch.Task.ChildName, false)
			if err != nil {
				return err
			}
			if match(ch.Task, &node) {
				row := childSummary(ch, p)
				if q.HistoryView == ports.HistoryPendingAcceptance {
					row.PendingAcceptance = !p.Stop && task.ParentAwaitingAcceptance(ch) && task.ParentActionObservation(ch).ProductID != ""
				}
				if err = appendRow(row); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if q.ParentTaskID != nil {
		target := ports.TaskTarget{TaskID: *q.ParentTaskID}
		_, p, ch, err := s.target(ctx, c, ports.OpStatus, target, "")
		if err != nil {
			return out, err
		}
		if p == nil || ch != nil {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
		if err := appendMembers(*p); err != nil {
			return out, err
		}
	} else {
		if s.Index == nil {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		step := 100
		cursor := q.Cursor
		for len(rows) <= limit {
			tasks, err := s.Authority.ClusterTasks(ctx, ports.ListRequest{Repo: q.Repo, Node: q.Node, Cursor: cursor, Limit: &step})
			if err != nil {
				return out, err
			}
			for _, t := range tasks {
				id := t.Task.ID
				if cursor != nil && id <= *cursor {
					return out, contract.Error(ports.ErrStateCorrupt, nil)
				}
				cursor = &id
				target := ports.TaskTarget{TaskID: id}
				_, err = s.authorize(ctx, c, ports.OpList, &target, nil, nil)
				if err != nil {
					if missing(err) {
						continue
					}
					return out, err
				}
				if match(t.Task, &t.Placement.Node.Node) {
					row := standaloneSummary(t)
					if q.HistoryView == ports.HistoryPendingAcceptance && t.Snapshot != nil && t.Desired != "stop" {
						var snapshot standaloneActionCheckpoint
						if json.Unmarshal(t.Snapshot.Document, &snapshot) != nil {
							return out, contract.Error(ports.ErrInvalidEvidence, &id)
						}
						row.PendingAcceptance = snapshot.manualPending(t.Spec) && snapshot.Execution.RunID != nil &&
							snapshot.Product.RunID == *snapshot.Execution.RunID && contract.ValidProduct(snapshot.Product.ID)
					}
					if err = appendRow(row); err != nil {
						return out, err
					}
				}
			}
			if len(tasks) < step {
				break
			}
		}
		// Member IDs are hashes of parent ID and child name. They can sort
		// before their owning parent, so apply the public cursor after expansion.
		cursor = nil
		for {
			ids, err := s.Index.ParentIDs(ctx, cursor, step)
			if err != nil {
				return out, err
			}
			for _, id := range ids {
				if cursor != nil && id <= *cursor {
					return out, contract.Error(ports.ErrStateCorrupt, nil)
				}
				cursor = &id
				target := ports.TaskTarget{TaskID: id}
				_, err = s.authorize(ctx, c, ports.OpList, &target, nil, nil)
				if err != nil {
					if missing(err) {
						continue
					}
					return out, err
				}
				p, err := s.Authority.Parent(ctx, id)
				if err != nil {
					return out, err
				}
				if match(p.Task, p.Definition.FinalExecution) {
					if err = appendRow(parentSummary(p)); err != nil {
						return out, err
					}
				}
				if err := appendMembers(p); err != nil {
					return out, err
				}
			}
			if len(ids) < step {
				break
			}
		}
	}
	slices.SortFunc(rows, func(a, b ports.TaskSummary) int { return strings.Compare(string(a.Task.ID), string(b.Task.ID)) })
	for i := 1; i < len(rows); i++ {
		if rows[i-1].Task.ID == rows[i].Task.ID {
			return out, contract.Error(ports.ErrTaskIDCollision, &rows[i].Task.ID)
		}
	}
	out.HasMore = len(rows) > limit
	out.Tasks = rows[:min(len(rows), limit)]
	if out.HasMore {
		out.NextCursor = &out.Tasks[len(out.Tasks)-1].Task.ID
	}
	return out, nil
}
