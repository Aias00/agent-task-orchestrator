package host

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// SourceContext keeps standalone reads out of worker journals and replicas.
func (q *LocalQueries) SourceContext(ctx context.Context) (context.Context, error) {
	if q.App != nil && q.App.NodeStore {
		return ctx, contract.Error(ports.ErrForbidden, nil)
	}
	return WithoutExecutionReplicas(ctx), nil
}

func (q *LocalQueries) List(ctx context.Context, c ports.Caller, req ports.ListRequest) (ports.TaskList, error) {
	var out ports.TaskList
	if !task.ValidHistoryView(req.HistoryView) || req.Cursor != nil && !contract.ValidID(string(*req.Cursor), "task") {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if req.HistoryView != ports.HistoryDefault && q.App != nil && q.App.NodeStore {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := q.authorize(ctx, c, ports.OpList, nil, req.Repo); err != nil {
		return out, err
	}
	paged := req.Limit != nil || req.Cursor != nil || req.HistoryView != ports.HistoryDefault
	limit := 50
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > 100 {
		return out, contract.Error(ports.ErrUsage, nil)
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
	if req.ViewBinding != "" {
		// Network calls also bind effective grants, including for empty pages.
		// Preserve the trusted CLI's existing ledger binding.
		ledger, err := q.Store.LedgerIdentity()
		if err != nil {
			return out, err
		}
		p, _ := auth.PrincipalFromContext(ctx)
		binding := []any{req.ViewBinding, c.Principal, q.Layout.TasksDB, ledger, key}
		if c != auth.LocalCaller() {
			binding = append(binding, p.Repos, p.TaskWorkspaces, p.WorkspaceOwners)
		}
		view, err := contract.Digest(binding)
		if err != nil {
			return out, err
		}
		out.ViewDigest = view
	}
	out.Tasks = []ports.TaskSummary{}
	appendTask := func(row ports.TaskSummary, standalone *ports.TaskRecord) error {
		id := row.Task.ID
		if key != nil && row.Task.Repository.Key != *key || req.Cursor != nil && id <= *req.Cursor ||
			paged && len(out.Tasks) > limit && id >= out.Tasks[limit].Task.ID {
			return nil
		}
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
		} else if c == auth.LocalCaller() && req.HistoryView == ports.HistoryDefault {
			row.Task.Repository.Alias = ports.RepoAlias(row.Task.Repository.Root)
		} else {
			row.Task.Repository.Alias = ""
			row.Task.Repository = q.publicRepository(ctx, c, row.Task.Repository)
		}
		row.History, err = q.historySummary(ctx, c, row.Task)
		if err != nil {
			return err
		}
		if standalone != nil && req.HistoryView == ports.HistoryPendingAcceptance && standalone.Product != nil &&
			(task.HasManualCriteria(standalone.Spec) || task.NeedsManualAcceptance(string(row.State), row.Blocker)) {
			row.PendingAcceptance, err = q.Store.PendingManualDecision(ctx, id, nil)
			if err != nil {
				return err
			}
		}
		if !task.MatchesHistoryView(row, req.HistoryView) {
			return nil
		}
		if c == auth.LocalCaller() && q.App != nil && req.HistoryView == ports.HistoryDefault && row.Task.Kind == ports.StandaloneTask {
			row.Followup, err = q.Store.Followup(ctx, id, q.App.FollowupVersion)
			if err != nil {
				return err
			}
		}
		if !paged {
			out.Tasks = append(out.Tasks, row)
			return nil
		}
		pos, _ := slices.BinarySearchFunc(out.Tasks, id, func(row ports.TaskSummary, id ports.TaskID) int {
			return cmp.Compare(row.Task.ID, id)
		})
		out.Tasks = slices.Insert(out.Tasks, pos, row)
		if len(out.Tasks) > limit+1 {
			out.Tasks = out.Tasks[:limit+1]
		}
		return nil
	}
	if req.ParentTaskID == nil {
		after := req.Cursor
		for {
			const batch = 100
			var rows []ports.TaskRecord
			var err error
			if paged {
				rows, err = q.Store.StandaloneTaskPage(ctx, key, after, batch)
			} else {
				rows, err = q.Store.Tasks(ctx, key)
			}
			if err != nil {
				return out, err
			}
			for _, row := range rows {
				if row.Summary.Task.Kind == ports.StandaloneTask {
					if err := appendTask(row.Summary, &row); err != nil {
						return out, err
					}
				}
			}
			if !paged || len(rows) < batch || len(out.Tasks) > limit {
				break
			}
			after = &rows[len(rows)-1].Summary.Task.ID
		}
	}
	if q.Parent != nil {
		parents, ok := q.Parent.Service.Authority.(*sqlite.Parents)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		appendParent := func(id ports.TaskID) error {
			var repo *ports.RepoAlias
			if req.ParentTaskID != nil {
				repo = req.Repo
			}
			if err := q.authorize(ctx, c, ports.OpList, &ports.TaskTarget{TaskID: id}, repo); err != nil {
				if req.ParentTaskID == nil && contract.PublicError(err).Code == ports.ErrNotFound {
					return nil
				}
				return err
			}
			p, err := parents.Parent(ctx, id)
			if err != nil {
				return err
			}
			if req.ParentTaskID == nil {
				if err := appendTask(ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}, nil); err != nil {
					return err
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
					Dependencies:      dependencies[ch.Task.ChildName],
					PendingAcceptance: req.HistoryView == ports.HistoryPendingAcceptance && !p.Stop && task.ParentAwaitingAcceptance(ch) && task.ParentActionObservation(ch).ProductID != ""}, nil); err != nil {
					return err
				}
			}
			return nil
		}
		if req.ParentTaskID != nil {
			if err := appendParent(*req.ParentTaskID); err != nil {
				return out, err
			}
		} else {
			var after ports.TaskID
			for {
				const batch = 100
				ids, err := parents.LocalParentIDPage(ctx, after, batch)
				if err != nil {
					return out, err
				}
				for _, id := range ids {
					if err := appendParent(id); err != nil {
						return out, err
					}
				}
				if len(ids) < batch {
					break
				}
				after = ids[len(ids)-1]
			}
		}
	} else if req.ParentTaskID != nil {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	if !paged {
		slices.SortFunc(out.Tasks, func(a, b ports.TaskSummary) int {
			if updated := b.Updated.Compare(a.Updated); updated != 0 {
				return updated
			}
			return cmp.Compare(a.Task.ID, b.Task.ID)
		})
		return out, nil
	}
	if len(out.Tasks) > limit {
		out.Tasks = out.Tasks[:limit]
		next := out.Tasks[limit-1].Task.ID
		out.NextCursor, out.HasMore = &next, true
	}
	return out, nil
}
