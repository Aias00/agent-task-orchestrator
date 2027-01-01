package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) ActionItems(ctx context.Context, c ports.Caller, req ports.ActionItemsRequest) (out ports.ActionItemsPage, err error) {
	if q.Store == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if req.Node != nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if q.App != nil && q.App.NodeStore {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	if err := q.authorize(ctx, c, ports.OpActionItems, nil, req.Repo); err != nil {
		return out, err
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	local := c == auth.LocalCaller()
	visible := func(id ports.TaskID) (bool, error) {
		err := q.authorize(ctx, c, ports.OpActionItems, &ports.TaskTarget{TaskID: id}, req.Repo)
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrNotFound {
			return false, nil
		}
		return err == nil, err
	}
	repoAlias := func(repo ports.Repository) ports.RepoAlias {
		if req.Repo != nil {
			return *req.Repo
		}
		var aliases []ports.RepoAlias
		for alias, registered := range q.Repos {
			if repoMatches(repo, registered) && (local || principal.Repos[alias]) {
				aliases = append(aliases, alias)
			}
		}
		slices.Sort(aliases)
		if len(aliases) > 0 {
			return aliases[0]
		}
		return ""
	}
	var rows []ports.ActionItem
	var gaps []ports.ActionItemGap
	facts, err := q.Store.ActionItemTasks(ctx)
	if err != nil {
		return out, err
	}
	members := map[ports.TaskID]sqlite.ActionItemTask{}
	for _, fact := range facts {
		if fact.Origin == "child_task" {
			members[fact.Task.ID] = fact
			continue
		}
		if req.ParentID != nil || fact.Task.Kind != ports.StandaloneTask {
			continue
		}
		if req.Repo != nil && !repoMatches(q.Repos[*req.Repo], fact.Task.Repository) {
			continue
		}
		alias := repoAlias(fact.Task.Repository)
		if !local && alias == "" && !contract.IsWorkspace(q.App.WorkspaceDir, fact.Task.Repository) {
			continue
		}
		ok, err := visible(fact.Task.ID)
		if err != nil {
			return out, err
		}
		if ok {
			base := task.ActionItemBase(fact.Task, alias, nil, fact.ActionObservation, "current")
			rows = task.AppendActionItems(rows, base, fact.ActionObservation, fact.Manual, fact.Unknown, "")
			if local && !req.QuestionsOnly && fact.Follow != nil {
				if fact.Unknown && len(rows) > 0 && rows[len(rows)-1].Type == ports.ActionReconciliation {
					rows[len(rows)-1].FollowThrough = fact.Follow
				} else {
					rows = task.AppendFollowThroughItem(rows, base, *fact.Follow)
				}
			}
		}
	}
	if q.Parent == nil && req.ParentID != nil {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	if q.Parent != nil {
		authority, ok := q.Parent.Service.Authority.(*sqlite.Parents)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		ids, err := authority.LocalParentIDs(ctx)
		if err != nil {
			return out, err
		}
		if req.ParentID != nil && !slices.Contains(ids, *req.ParentID) {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
		for _, id := range ids {
			if req.ParentID != nil && id != *req.ParentID {
				continue
			}
			p, err := authority.Parent(ctx, id)
			if err != nil {
				return out, err
			}
			alias := repoAlias(p.Task.Repository)
			if req.Repo != nil && !repoMatches(q.Repos[*req.Repo], p.Task.Repository) || !local && alias == "" {
				if req.ParentID != nil {
					return out, contract.Error(ports.ErrNotFound, nil)
				}
				continue
			}
			ok, err := visible(id)
			if err != nil {
				return out, err
			}
			if !ok {
				if req.ParentID != nil {
					return out, contract.Error(ports.ErrNotFound, nil)
				}
				continue
			}
			if !req.QuestionsOnly {
				follow, err := parent.ReadFollowThrough(ctx, authority, c, p)
				if err != nil {
					return out, err
				}
				for _, f := range follow {
					if member, found := members[f.TaskID]; found && record.Equal(member.RunID, f.RunID) &&
						record.Equal(member.Generation, f.Generation) && (member.Unknown || member.Manual || len(member.Questions) != 0) {
						continue
					}
					if slices.ContainsFunc(p.Children, func(ch ports.ChildSnapshot) bool {
						return ch.Task.ID == f.TaskID && (task.UnknownActionState(ch.State, nil) || task.ParentProductChanged(p, ch))
					}) || p.Final.Task.ID == f.TaskID && task.UnknownActionState(p.Final.State, nil) {
						continue
					}
					base := task.ActionItemBase(ports.TaskBinding{ID: f.TaskID, ParentID: f.ParentID, Generation: f.Generation},
						alias, nil, ports.ActionObservation{RunID: f.RunID, ObservedAt: f.Since}, "current")
					rows = task.AppendFollowThroughItem(rows, base, f)
				}
			}
			for _, ch := range append(slices.Clone(p.Children), p.Final) {
				obs := task.ParentActionObservation(ch)
				// The member store owns the question set, type and occurrence together.
				obs.Questions, obs.QuestionOccurrences, obs.ReviewBudgetID = nil, nil, ""
				obs.RecoveryEvent, obs.ObservedAt = nil, &p.Updated
				unknown := task.UnknownActionState(ch.State, nil)
				fact, found := members[ch.Task.ID]
				matched := found && repoMatches(fact.Task.Repository, ch.Task.Repository) &&
					record.Equal(fact.Task.ParentID, ch.Task.ParentID) &&
					record.Equal(fact.RunID, ch.RunID) && record.Equal(fact.Task.Generation, &ch.Generation) && ch.RunID != nil
				if matched {
					if !p.Stop && ch.State != "stopped" && ch.State != "invalidated" && ch.State != "invalidating" {
						obs.Questions, obs.QuestionOccurrences, obs.ReviewBudgetID = fact.Questions, fact.QuestionOccurrences, fact.ReviewBudgetID
					}
					obs.RecoveryEvent = fact.RecoveryEvent
					unknown = unknown || fact.Unknown
				}
				freshness := "current"
				if !p.Stop && ch.State == "waiting_input" && !matched {
					freshness = "last_known"
					gaps = append(gaps, ports.ActionItemGap{Source: "local", TaskID: ch.Task.ID, ObservedAt: obs.ObservedAt, Code: "question_refs_unavailable"})
				}
				if !p.Stop && task.ParentAwaitingAcceptance(ch) && obs.Acceptance == nil {
					gaps = append(gaps, ports.ActionItemGap{Source: "local", TaskID: ch.Task.ID, ObservedAt: obs.ObservedAt, Code: "product_binding_unavailable"})
				}
				base := task.ActionItemBase(ch.Task, alias, nil, obs, freshness)
				if !unknown && task.ParentProductChanged(p, ch) {
					rows = append(rows, task.ProductChangedItem(base, *ch.RunID))
					continue
				}
				rows = task.AppendActionItems(rows, base, obs, !p.Stop && task.ParentAwaitingAcceptance(ch), unknown, "")
			}
		}
	}
	if access, board := auth.BoardAccessFrom(ctx); board && !access.Answer {
		// Personal inbox pages contain only questions the user can answer.
		rows = nil
	} else if req.QuestionsOnly {
		rows, err = task.AnswerableActionItems(rows, func(id ports.TaskID) (bool, error) {
			err := q.authorize(ctx, c, ports.OpAnswer, &ports.TaskTarget{TaskID: id}, req.Repo)
			if record.Is(err, ports.ErrForbidden) || record.Is(err, ports.ErrNotFound) {
				return false, nil
			}
			return err == nil, err
		})
		if err != nil {
			return out, err
		}
	}
	grants, err := json.Marshal([]any{principal.Repos, principal.WorkspaceOwners})
	if err != nil {
		return out, err
	}
	key := auth.ActionItemsCursorKey(ctx, c, q.Layout.TasksDB) + "\x00" + string(grants)
	if req.IncludeViewDigest {
		ledger, err := q.Store.LedgerIdentity()
		if err != nil {
			return out, err
		}
		key += "\x00" + string(ledger)
	}
	return task.PageActionItems(c, key, req, rows, gaps)
}
