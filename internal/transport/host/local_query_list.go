package host

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) List(ctx context.Context, c ports.Caller, req ports.ListRequest) (ports.TaskList, error) {
	var out ports.TaskList
	if err := q.authorize(ctx, c, ports.OpList, nil, req.Repo); err != nil {
		return out, err
	}
	var key *ports.RepoKey
	if req.Repo != nil {
		repo := q.Repos[*req.Repo]
		key = &repo.Key
	}
	if req.LocalRepoPath != nil {
		if c != auth.LocalCaller() || req.Repo != nil {
			return out, contract.Error(ports.ErrUsage, nil)
		}
		repo, err := q.App.ResolveRepository(ctx, *req.LocalRepoPath)
		if err != nil {
			return out, err
		}
		key = &repo.Key
	}
	out.Tasks = []ports.TaskSummary{}
	appendTask := func(row ports.TaskSummary) error {
		if key != nil && row.Task.Repository.Key != *key {
			return nil
		}
		id := row.Task.ID
		err := q.authorize(ctx, c, ports.OpList, &ports.TaskTarget{TaskID: id}, req.Repo)
		if err != nil {
			var api *ports.APIError
			if errors.As(err, &api) && api.Code == ports.ErrNotFound {
				return nil
			}
			return err
		}
		if req.Repo != nil {
			row.Task.Repository.Alias = *req.Repo
		} else if c == auth.LocalCaller() {
			row.Task.Repository.Alias = ports.RepoAlias(row.Task.Repository.Root)
		} else {
			principal, _ := auth.PrincipalFromContext(ctx)
			for alias, repo := range q.Repos {
				if principal.Repos[alias] && repoMatches(repo, row.Task.Repository) {
					row.Task.Repository.Alias = alias
					break
				}
			}
		}
		if c == auth.LocalCaller() && row.Task.Kind == ports.StandaloneTask {
			row.Followup, err = q.Store.Followup(ctx, id, q.App.FollowupVersion)
			if err != nil {
				return err
			}
		}
		out.Tasks = append(out.Tasks, row)
		return nil
	}
	if req.ParentTaskID == nil {
		rows, err := q.Store.Tasks(ctx, key)
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			if row.Summary.Task.Kind == ports.StandaloneTask {
				if err := appendTask(row.Summary); err != nil {
					return out, err
				}
			}
		}
	}
	if q.Parent != nil {
		parents, ok := q.Parent.Service.Authority.(*sqlite.Parents)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		ids := []ports.TaskID{}
		if req.ParentTaskID != nil {
			if err := q.authorize(ctx, c, ports.OpList, &ports.TaskTarget{TaskID: *req.ParentTaskID}, req.Repo); err != nil {
				return out, err
			}
			ids = append(ids, *req.ParentTaskID)
		} else {
			var err error
			ids, err = parents.LocalParentIDs(ctx)
			if err != nil {
				return out, err
			}
		}
		for _, id := range ids {
			p, err := parents.Parent(ctx, id)
			if err != nil {
				return out, err
			}
			if req.ParentTaskID == nil {
				if err := appendTask(ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}); err != nil {
					return out, err
				}
			}
			members := make(map[string]ports.TaskID, len(p.Children))
			for _, ch := range p.Children {
				members[ch.Task.ChildName] = ch.Task.ID
			}
			dependencies := make(map[string][]ports.TaskID, len(p.Children)+1)
			for _, def := range append(slices.Clone(p.Definition.Children), task.FinalDefinition(p.Definition)) {
				deps := make([]ports.TaskID, 0, len(def.DependsOn))
				for _, name := range def.DependsOn {
					deps = append(deps, members[name])
				}
				dependencies[def.Name] = deps
			}
			for _, ch := range append(slices.Clone(p.Children), p.Final) {
				if err := appendTask(ports.TaskSummary{Task: ch.Task, State: ports.TaskState(ch.State), Updated: p.Updated,
					Dependencies: dependencies[ch.Task.ChildName]}); err != nil {
					return out, err
				}
			}
		}
	} else if req.ParentTaskID != nil {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	if req.Cursor == nil && req.Limit == nil {
		slices.SortFunc(out.Tasks, func(a, b ports.TaskSummary) int {
			if updated := b.Updated.Compare(a.Updated); updated != 0 {
				return updated
			}
			return cmp.Compare(a.Task.ID, b.Task.ID)
		})
		return out, nil
	}
	limit := 50
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	slices.SortFunc(out.Tasks, func(a, b ports.TaskSummary) int { return cmp.Compare(a.Task.ID, b.Task.ID) })
	if req.Cursor != nil {
		start, found := slices.BinarySearchFunc(out.Tasks, *req.Cursor, func(row ports.TaskSummary, id ports.TaskID) int {
			return cmp.Compare(row.Task.ID, id)
		})
		if found {
			start++
		}
		out.Tasks = out.Tasks[start:]
	}
	if len(out.Tasks) > limit {
		out.Tasks = out.Tasks[:limit]
		next := out.Tasks[limit-1].Task.ID
		out.NextCursor, out.HasMore = &next, true
	}
	return out, nil
}
