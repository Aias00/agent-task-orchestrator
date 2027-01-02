package host

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) Status(ctx context.Context, c ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	view, err := q.statusTarget(ctx, c, req)
	if err == nil {
		view.Task.History, err = q.historySummary(ctx, c, view.Task.Task)
	}
	return view, err
}

func (q *LocalQueries) statusTarget(ctx context.Context, c ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	scope, err := q.authorizeScope(ctx, c, ports.OpStatus, &req.Target, nil)
	if err != nil {
		return ports.StatusView{}, err
	}
	req.IncludeRecovery = !req.HideRecovery && q.authorize(ctx, c, ports.OpRecover, &req.Target, nil) == nil
	if q.Parent != nil {
		if scope.Task != nil && scope.Task.Kind != ports.StandaloneTask {
			p, ch, err := q.Parent.Service.Target(ctx, c, ports.OpStatus, req.Target, "")
			if err != nil {
				return ports.StatusView{}, err
			}
			if ch == nil {
				if req.Activity != nil && req.Activity.Limit > 0 {
					return ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}}, nil
				}
				samples := parentactivity.Collect(ctx, p, func(ctx context.Context, child ports.ChildSnapshot, binding ports.ActivityBinding) *ports.MemberActivity {
					if !parent.MemberStatusAllowed(ctx, q.Auth, c, child) {
						return nil
					}
					return q.memberActivity(ctx, child.Task, binding, nil)
				})
				activity := parentactivity.Summary(p, samples, time.Now().UTC())
				p.Activity = &activity
				observations := make(map[ports.TaskID]*ports.StatusView)
				observeEvidence := func(member ports.ChildSnapshot) *ports.StatusView {
					member.Observation = nil
					read := ports.StatusRequest{CheckHistory: req.CheckHistory, VerifyRequirementProduct: true}
					if q.observeMember(ctx, c, read, &member, p.Definition.Digest) == nil {
						observations[member.Task.ID] = member.Observation
					}
					return member.Observation
				}
				if req.Overview {
					p.RequirementChecks = make(map[string]ports.RequirementVerification)
				}
				coverage := parent.ReadRequirementCoverage(ctx, p, q.Parent.Service.Authority, q.Auth, c, observeEvidence)
				if req.Overview {
					rejection := parent.ReadFinalReviewRejection(ctx, p, q.Parent.Service.Authority, q.Auth, c, observeEvidence)
					return ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated},
						Parent: &p, RequirementCoverage: coverage, FinalReviewRejection: rejection}, nil
				}
				req.IncludeRecovery = false
				observe := func(member *ports.ChildSnapshot) error {
					if !parent.MemberStatusAllowed(ctx, q.Auth, c, *member) {
						member.Observation, member.Artifact, member.Approval = nil, nil, nil
						return nil
					}
					if observed, read := observations[member.Task.ID]; read {
						if observed != nil {
							public := *observed
							public.RequirementProduct = nil
							member.Observation = &public
						}
						return nil
					}
					return q.observeMember(ctx, c, req, member, p.Definition.Digest)
				}
				for i := range p.Children {
					if err := observe(&p.Children[i]); err != nil {
						return ports.StatusView{}, err
					}
				}
				if err := observe(&p.Final); err != nil {
					return ports.StatusView{}, err
				}
				p.Task.Repository = q.publicRepository(ctx, c, p.Task.Repository)
				view := ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}, Parent: &p,
					Execution: ports.ExecutionView{Policy: ports.ObserverOnly, Source: "local_parent"}, RequirementCoverage: coverage}
				view.ParentExceptionInbox, err = parent.ReadExceptionInbox(ctx, q.Parent.Service.Authority, c, p.Task.ID, q.Layout.ParentNotificationPolicy)
				if err != nil {
					return ports.StatusView{}, err
				}
				view.FollowThrough, err = parent.ReadFollowThrough(ctx, q.Parent.Service.Authority, c, p)
				if err != nil {
					return ports.StatusView{}, err
				}
				if history, ok := q.Parent.Service.Authority.(record.ParentNoticeHistory); ok {
					notices, err := history.ParentNoticeHistory(ctx, p.Task.ID)
					if err != nil {
						return ports.StatusView{}, err
					}
					if len(notices) != 0 {
						view.Document, err = contract.Encode(map[string]any{"parent_exception_delivery": notices})
						if err != nil {
							return ports.StatusView{}, err
						}
					}
				}
				return view, nil
			}
			if req.Surface {
				ch.Task.Repository = q.publicRepository(ctx, c, ch.Task.Repository)
			}
			// Handling belongs to the authorized parent checkpoint, including
			// before launch or while the local execution row is an older binding.
			memberStatus := func(view ports.StatusView) (ports.StatusView, error) {
				if ch.ConflictRepair != nil {
					var doc record.Object
					if len(view.Document) > 0 {
						if err := json.Unmarshal(view.Document, &doc); err != nil {
							return ports.StatusView{}, err
						}
					}
					if doc == nil {
						doc = record.Object{}
					}
					if err := doc.Set("conflict_repair", ch.ConflictRepair); err != nil {
						return ports.StatusView{}, err
					}
					var err error
					view.Document, err = json.Marshal(doc)
					if err != nil {
						return ports.StatusView{}, err
					}
				}
				if req.Surface {
					return view, nil
				}
				rows, err := parent.ReadMemberFollowThrough(ctx, q.Parent.Service.Authority, c, p, *ch)
				view.FollowThrough = rows
				return view, err
			}
			row, active, err := q.Store.WatchdogTarget(ctx, ch.Task.ID)
			if err != nil {
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrNotFound {
					return ports.StatusView{}, err
				}
				view := presentation.MemberSurfaceView(p, *ch)
				if !req.Surface {
					view = ports.StatusView{Task: view.Task, AcceptanceOccurrence: view.AcceptanceOccurrence}
				}
				return memberStatus(view)
			}
			if !record.Equal(runID(active), ch.RunID) || !record.Equal(row.Summary.Task.Generation, &ch.Generation) ||
				!record.Equal(row.Summary.Task.ParentID, ch.Task.ParentID) {
				ch.Task.Repository = q.publicRepository(ctx, c, ch.Task.Repository)
				if req.Surface {
					return presentation.MemberSurfaceView(p, *ch), nil
				}
				return memberStatus(ports.StatusView{Task: ports.TaskSummary{Task: ch.Task, State: ports.TaskState(ch.State), Updated: p.Updated},
					AcceptanceOccurrence: task.PendingMemberDecision(p.Stop, *ch), Execution: ports.ExecutionView{Activity: ports.ObservationUnknown, Policy: ports.ObserverOnly, Source: "local_parent"}})
			}
			view, err := q.status(ctx, req, row, active)
			if err == nil {
				source := row.Spec
				source.Digest = p.Definition.Digest
				q.acceptanceSources(ctx, c, &view, source)
			}
			view.Task.Task = ch.Task
			view.AcceptanceOccurrence = task.PendingMemberDecision(p.Stop, *ch)
			view.Task.Task.Repository = q.publicRepository(ctx, c, ch.Task.Repository)
			if req.Surface && err == nil {
				ch.Observation = &view
				return presentation.MemberSurfaceView(p, *ch), nil
			}
			if err != nil {
				return view, err
			}
			return memberStatus(view)
		}
	}
	row, active, err := q.Store.WatchdogTarget(ctx, req.Target.TaskID)
	if err != nil {
		return ports.StatusView{}, err
	}
	if row.Summary.Task.Kind != ports.StandaloneTask {
		return ports.StatusView{}, contract.Error(ports.ErrParentTaskControl, &req.Target.TaskID)
	}
	if c == auth.LocalCaller() {
		row.Summary.Followup, err = q.Store.Followup(ctx, req.Target.TaskID, q.App.FollowupVersion)
		if err != nil {
			return ports.StatusView{}, err
		}
	}
	row.Summary.Task.Repository = q.publicRepository(ctx, c, row.Summary.Task.Repository)
	view, err := q.status(ctx, req, row, active)
	if err == nil {
		q.acceptanceSources(ctx, c, &view, row.Spec)
		if c == auth.LocalCaller() {
			view.FollowThrough, err = q.Store.ReadNoticeFollowThrough(ctx, row, runID(active))
			if err != nil {
				return ports.StatusView{}, err
			}
		}
		if c == auth.LocalCaller() && q.App != nil && !q.App.NodeStore && q.App.RemoteDeliveryJournal != nil {
			view.RemoteDelivery, err = q.App.RemoteDeliveryJournal.RemoteDeliveryReceipts(ctx, req.Target.TaskID)
			if err != nil {
				return ports.StatusView{}, err
			}
		}
		var lineage ports.RetryLineage
		lineage, err = q.Store.RetryLineage(ctx, req.Target.TaskID)
		if lineage.Predecessor != nil && q.authorize(ctx, c, ports.OpStatus, &ports.TaskTarget{TaskID: lineage.Predecessor.Source.Task}, nil) != nil {
			lineage.Predecessor = nil
		}
		lineage.Replacements = slices.DeleteFunc(lineage.Replacements, func(relation ports.RetryRelation) bool {
			return q.authorize(ctx, c, ports.OpStatus, &ports.TaskTarget{TaskID: relation.Replacement}, nil) != nil
		})
		if lineage.Predecessor != nil || len(lineage.Replacements) != 0 {
			view.RetryLineage = &lineage
		}
	}
	return view, err
}

func (q *LocalQueries) publicRepository(ctx context.Context, c ports.Caller, repository ports.Repository) ports.Repository {
	if repository.Alias != "" {
		return repository
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	for alias, configured := range q.Repos {
		if (c == auth.LocalCaller() || principal.Repos[alias]) && repoMatches(configured, repository) &&
			(repository.Alias == "" || alias < repository.Alias) {
			repository.Alias = alias
		}
	}
	if repository.Alias == "" && c == auth.LocalCaller() {
		repository.Alias = ports.RepoAlias(repository.Root)
	}
	return repository
}

func (q *LocalQueries) acceptanceSources(ctx context.Context, caller ports.Caller, view *ports.StatusView, spec ports.FrozenSpec) {
	if len(view.Criteria) == 0 {
		return
	}
	id := view.Task.Task.ID
	target := ports.TaskTarget{TaskID: id}
	if q.authorize(ctx, caller, ports.OpEvidence, &target, nil) != nil {
		presentation.HideAcceptanceSources(view.Criteria)
		return
	}
	limit := task.MaxInputRecords
	list, err := q.InputList(ctx, caller, ports.InputListRequest{Target: target, Page: ports.InputPage{Limit: &limit}})
	var suggestions map[string]ports.AcceptanceSource
	if view.Run != nil && view.Run.Binding.Task.ID == id && q.authorize(ctx, caller, ports.OpTrace, &target, nil) == nil {
		suggestions, _ = q.Store.AcceptanceSuggestions(ctx, id, view.Run.Binding.RunID)
	}
	presentation.BindAcceptanceSources(view.Criteria, id, id, spec, list, err, suggestions)
}
