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
	if q.HistoryView != ports.HistoryDefault {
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
	match := func(t ports.TaskSummary, n *ports.NodeID) bool {
		return (q.Cursor == nil || t.Task.ID > *q.Cursor) && (q.Repo == nil || t.Task.Repository.Alias == *q.Repo) && (q.Node == nil || n != nil && *n == *q.Node)
	}
	appendMembers := func(p ports.ParentSnapshot) error {
		for _, ch := range append(slices.Clone(p.Children), p.Final) {
			row := childSummary(ch, p)
			node, err := site(p, ch.Task.ChildName, false)
			if err != nil {
				return err
			}
			if match(row, &node) {
				rows = append(rows, row)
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
				row := ports.TaskSummary{Task: publicTask(t.Task), State: t.Status, Blocker: t.Fault}
				if t.Snapshot != nil {
					row.Updated = t.Snapshot.Task.Updated
				}
				if match(row, &t.Placement.Node.Node) {
					rows = append(rows, row)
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
				if row := parentSummary(p); match(row, p.Definition.FinalExecution) {
					rows = append(rows, row)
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
