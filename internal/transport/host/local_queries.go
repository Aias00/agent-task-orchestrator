package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/parentactivity"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// LocalQueries completes TaskQueries for standalone local authority. Parent and
// cluster projections remain on their respective TaskCommands backends.
type LocalQueries struct {
	App        *application.Local
	Parent     *application.ParentCommands
	Store      *sqlite.Local
	Git        *gitops.Repository
	Repos      map[ports.RepoAlias]ports.Repository
	Auth       ports.Authorizer
	Runtime    string
	Layout     Layout
	activities activitySamples
}

var _ ports.TaskQueries = (*LocalQueries)(nil)
var _ ports.ServiceHealth = (*LocalQueries)(nil)

func (q *LocalQueries) authorize(ctx context.Context, c ports.Caller, op ports.Operation, target *ports.TaskTarget, repo *ports.RepoAlias) error {
	if q.Auth == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	_, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Task: target, Repo: repo})
	return err
}

func (q *LocalQueries) Repositories(ctx context.Context, c ports.Caller) ([]ports.RepoAlias, error) {
	if err := q.authorize(ctx, c, ports.OpRepositories, nil, nil); err != nil {
		return nil, err
	}
	out := make([]ports.RepoAlias, 0, len(q.Repos))
	for alias := range q.Repos {
		if p, ok := auth.PrincipalFromContext(ctx); c.Origin == ports.OriginCLI || ok && p.Repos[alias] {
			out = append(out, alias)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (q *LocalQueries) WorktreeFacts(ctx context.Context, c ports.Caller, alias ports.RepoAlias) (any, error) {
	if err := q.authorize(ctx, c, ports.OpWorktreeFacts, nil, &alias); err != nil {
		return nil, err
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || !p.WorktreeRepos[alias] {
		return nil, contract.Error(ports.ErrForbidden, nil)
	}
	repo := q.Repos[alias]
	return q.Git.InspectWorktrees(ctx, repo, func(ctx context.Context, path, branch string) (string, string) {
		id := strings.TrimPrefix(branch, "ato/")
		if q.Store == nil || !contract.ValidID(id, "task") {
			return "", "unknown"
		}
		return q.Store.WorktreeCleanupLedger(ctx, repo, ports.TaskID(id), path)
	})
}

func (q *LocalQueries) Validate(ctx context.Context, c ports.Caller, src ports.SpecSource) (ports.ValidationReceipt, error) {
	return q.App.Validate(ctx, c, src)
}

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

func (q *LocalQueries) Status(ctx context.Context, c ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	if err := q.authorize(ctx, c, ports.OpStatus, &req.Target, nil); err != nil {
		return ports.StatusView{}, err
	}
	req.IncludeRecovery = q.authorize(ctx, c, ports.OpRecover, &req.Target, nil) == nil
	if q.Parent != nil {
		scope, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpStatus, Task: &req.Target})
		if err != nil {
			return ports.StatusView{}, err
		}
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
				coverage := parent.ReadRequirementCoverage(ctx, p, q.Parent.Service.Authority, q.Auth, c, func(member ports.ChildSnapshot) *ports.StatusView {
					member.Observation = nil
					read := ports.StatusRequest{CheckHistory: req.CheckHistory, VerifyRequirementProduct: true}
					if q.observeMember(ctx, c, read, &member, p.Definition.Digest) == nil {
						observations[member.Task.ID] = member.Observation
					}
					return member.Observation
				})
				if req.Overview {
					return ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated},
						Parent: &p, RequirementCoverage: coverage}, nil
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
					view.Document, err = json.Marshal(doc)
					if err != nil {
						return ports.StatusView{}, err
					}
				}
				return view, nil
			}
			if !record.Equal(runID(active), ch.RunID) || !record.Equal(row.Summary.Task.Generation, &ch.Generation) ||
				!record.Equal(row.Summary.Task.ParentID, ch.Task.ParentID) {
				ch.Task.Repository = q.publicRepository(ctx, c, ch.Task.Repository)
				if req.Surface {
					return presentation.MemberSurfaceView(p, *ch), nil
				}
				return ports.StatusView{Task: ports.TaskSummary{Task: ch.Task, State: ports.TaskState(ch.State), Updated: p.Updated},
					AcceptanceOccurrence: task.PendingMemberDecision(p.Stop, *ch), Execution: ports.ExecutionView{Activity: ports.ObservationUnknown, Policy: ports.ObserverOnly, Source: "local_parent"}}, nil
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
			return view, err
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

func (q *LocalQueries) observeMember(ctx context.Context, c ports.Caller, req ports.StatusRequest, member *ports.ChildSnapshot, parentSpec ports.SHA256) error {
	if member.RunID == nil {
		return nil
	}
	id := member.Task.ID
	row, run, err := q.Store.WatchdogTarget(ctx, id)
	if err != nil {
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrNotFound {
			return nil
		}
		return err
	}
	binding := row.Summary.Task
	if run == nil || run.Binding.RunID != *member.RunID ||
		!record.Equal(binding.ParentID, member.Task.ParentID) ||
		!record.Equal(binding.Generation, &member.Generation) {
		return nil
	}
	view, err := q.status(ctx, req, row, run)
	if err != nil && contract.PublicError(err).Code == ports.ErrBindingChanged {
		return nil
	}
	if err == nil {
		source := row.Spec
		source.Digest = parentSpec
		q.acceptanceSources(ctx, c, &view, source)
		member.Observation = &view
	}
	return err
}

func (q *LocalQueries) status(ctx context.Context, req ports.StatusRequest, row ports.TaskRecord, active *ports.RunRecord) (ports.StatusView, error) {
	view := ports.StatusView{Task: row.Summary}
	view.Execution.Policy = ports.ObserverOnly
	view.Execution.Source = "local_task"
	view.Execution.Current = true
	view.Execution.Activity = ports.ObservationUnknown
	run := active
	if a := req.Activity; a != nil {
		if a.Limit < 0 || a.Limit > 100 {
			return view, contract.Error(ports.ErrUsage, nil)
		}
		page, err := q.activity(ctx, row, run, *a)
		if err != nil && a.Limit > 0 {
			return view, err
		}
		view.Activity = &page
		if a.Limit > 0 {
			view.Run = run
			if run != nil {
				view.Execution.At = runtime.ActivityAt(q.Runtime, row.Summary.Task.ID, run.Binding.RunID)
			}
			if row.LegacyAdvisoryCompletion {
				view.Document = []byte(`{"legacy_advisory_completion":true}`)
			}
			return view, nil
		}
	}
	if run != nil {
		view.Run = run
		at := runtime.ActivityAt(q.Runtime, row.Summary.Task.ID, run.Binding.RunID)
		view.Execution.At = at
		if run.State == ports.RunRunning {
			view.Execution.Explanation.State = "unknown"
			if run.Executor != nil {
				ledger, owner, err := q.Store.RuntimeRun(ctx, row.Summary.Task.ID)
				if err != nil {
					return ports.StatusView{}, err
				}
				obs, inspectErr := (platform.Inspector{}).Inspect(ctx, *run.Executor)
				if ledger != nil && ledger.Binding.RunID == run.Binding.RunID && owner != nil &&
					owner.Process != nil && *owner.Process == *run.Executor && owner.Declaration.Policy == ports.ObserverOnly && owner.Declaration.Handover == ports.RuntimeHandoverVersion &&
					owner.Declaration.Schema == ports.LocalSchemaVersion &&
					inspectErr == nil && obs.Identity == *run.Executor && obs.Disposition == ports.ProcessLive {
					view.Execution.Activity = ports.ObservationWitnessed
					view.Execution.Explanation.State = "active"
				}
			}
		} else {
			view.Execution.Explanation.State = string(run.State)
		}
		inputs, handoff, environment, err := runtime.ReadExecutionView(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return ports.StatusView{}, err
		}
		view.Execution.Inputs = inputs
		view.Execution.Handoff = handoff
		view.Execution.Environment = environment
		if p := row.Product; p != nil && contract.ValidProduct(p.ID) && p.InputRevision != nil && p.InputSHA256 != nil &&
			contract.ValidSHA(*p.InputSHA256) && contract.ValidID(string(p.Run.RunID), "run") {
			view.Execution.InputCoverage = &ports.InputCoverage{
				Product: p.ID, Run: p.Run.RunID, Revision: *p.InputRevision, Generation: row.Summary.Task.Generation,
			}
			if p.Run.RunID == run.Binding.RunID {
				view.Execution.InputCoverage.At = run.FinishedAt
			}
		}
		if handoff != nil {
			bound := *run
			bound.Binding.Attempt = handoff.Binding.Attempt
			view.Run = &bound
		}
	} else {
		view.Execution.Explanation.State = string(row.Summary.State)
	}
	uncertainty, err := q.Store.ExecutionUncertainty(ctx, row.Summary.Task.ID, runID(run))
	if err != nil {
		return ports.StatusView{}, err
	}
	if run == nil || run.State == ports.RunSettled {
		view.Execution.Explanation.State = "idle"
		uncertainChild := false
		if run != nil && run.Child != nil {
			obs, inspectErr := (platform.Inspector{}).Inspect(ctx, *run.Child)
			uncertainChild = inspectErr != nil || obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessOther
		}
		if uncertainty != nil || uncertainChild {
			view.Execution.Explanation.State = "unknown"
		}
	} else if view.Execution.Activity != ports.ObservationWitnessed {
		view.Execution.Explanation.State = "unknown"
	}
	if view.Execution.Explanation.State != "unknown" {
		uncertainty = nil
	}
	checks, criteria, err := q.Store.VerificationSnapshot(ctx, row.Summary.Task, req.CheckHistory)
	if err != nil {
		return ports.StatusView{}, err
	}
	if run != nil {
		if progress, err := q.Store.ReadCheckProgress(ctx, row.Summary.Task.ID, run.Binding.RunID); err == nil &&
			(progress.Current != nil || progress.LastSettled != nil) {
			view.Execution.CheckProgress = &progress
		}
		view.Quota, err = q.Store.QuotaStatus(ctx, row.Summary.Task.ID, runID(run), time.Now())
		if err != nil {
			return ports.StatusView{}, err
		}
	}
	view.Checks, view.Criteria = checks, criteria
	handoff, err := q.Store.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: row.Summary.Task.ID})
	if err != nil {
		return ports.StatusView{}, err
	}
	if handoff.Open != nil {
		view.HostCheckHandoff = task.HostCheckTaskGuidance(handoff, row, runID(run))
		if run != nil && run.State == ports.RunRunning && view.Execution.Activity == ports.ObservationWitnessed {
			task.SetHostContinuationStage(view.HostCheckHandoff, parentactivity.ReadStage(run.Stage, run.Binding.RunID).ID)
		}
		if handoff.Plan != nil && handoff.Plan.Environment == nil {
			view.Execution.HostCheck = task.ExplainHostCheck(handoff)
		}
	}
	view.Execution.Verification, err = q.Store.ReadVerificationLedger(ctx, row.Summary.Task, req.CheckHistory)
	if err != nil {
		return ports.StatusView{}, err
	}
	if req.VerifyRequirementProduct && view.Execution.Explanation.State != "unknown" {
		view.RequirementProduct = q.requirementProduct(ctx, row, run)
	}
	sample, alerts, sampleErr := q.Store.ReadWatchdog(ctx, row.Summary.Task.ID)
	service, watchErr := q.Layout.ObserverStatus(ctx)
	observerView := presentation.Watchdog(row, run, sample, alerts, service, time.Now())
	if sampleErr != nil || watchErr != nil {
		observerView = map[string]any{"state": "unavailable", "sample_error": "MONITOR_RECORD_UNAVAILABLE", "alerts": []any{},
			"observation": map[string]any{"state": "observer_unavailable", "current": false}}
	}
	id := row.Summary.Task.ID
	view.Intervention, err = q.Store.Intervention(ctx, row, runID(run))
	if err != nil {
		return ports.StatusView{}, err
	}
	if n := view.Intervention; n != nil && n.Event == ports.BoardNoticeStalled && !currentObserverSample(service, n.ObservedAt) {
		view.Intervention = nil
	}
	document := map[string]any{"legacy_advisory_completion": row.LegacyAdvisoryCompletion, "watchdog": observerView, "stop_requested": row.Stop}
	if view.Intervention != nil {
		raw, err := json.Marshal(view.Intervention)
		if err != nil {
			return ports.StatusView{}, err
		}
		document["intervention_notice"] = json.RawMessage(raw)
	}
	if run != nil && row.Summary.Blocker != nil &&
		(*row.Summary.Blocker == "WORKER_BLOCKED" || *row.Summary.Blocker == "NEEDS_INPUT") {
		receipt, err := q.Store.WorkerBlocker(ctx, id, run.Binding.RunID)
		if err != nil {
			return ports.StatusView{}, err
		}
		if q.allowsWorkerBlocker(receipt) {
			raw, err := json.Marshal(receipt)
			if err != nil {
				return ports.StatusView{}, err
			}
			document["worker_blocker"] = json.RawMessage(raw)
		}
	}
	if row.Summary.Task.Kind == ports.StandaloneTask && row.Summary.State == "completed" &&
		row.Origin.Kind == contract.FeishuTaskOrigin && row.Origin.SessionID != nil &&
		req.ResultBinding != "" && *row.Origin.SessionID == req.ResultBinding && row.Product != nil {
		summary, err := q.Store.FeishuFinalSummary(ctx, id, *row.Product)
		if err != nil {
			return ports.StatusView{}, err
		}
		if summary != "" {
			document["final_summary"] = summary
		}
	}
	var liveReviewRun *ports.RunID
	if view.Execution.Activity == ports.ObservationWitnessed {
		liveReviewRun = runID(run)
	}
	acp, err := q.Store.ACPReviewStatus(ctx, id, liveReviewRun)
	if err != nil {
		return ports.StatusView{}, err
	}
	if acp != nil {
		document["acpx_reviewer"] = acp
	}
	if run != nil && row.Summary.Blocker != nil && *row.Summary.Blocker == "INVALID_PROTOCOL" {
		detail, err := q.Store.ReviewFailureDetail(ctx, id, run.Binding.RunID)
		if err != nil {
			return ports.StatusView{}, err
		}
		if len(detail) > 0 && len(detail) <= 2000 {
			env := os.Environ()
			var secrets []string
			for _, name := range credentialNames() {
				secrets = append(secrets, os.Getenv(name))
			}
			document["next_step"] = string(provider.Redact([]byte(detail), provider.Secrets(env, secrets)))
		}
	}
	if run != nil && row.Summary.Blocker != nil && *row.Summary.Blocker == "AUTH_BLOCKED" {
		evidence, err := q.Store.AuthenticationEvidence(ctx, id, run.Binding.RunID)
		if err != nil {
			return ports.StatusView{}, err
		}
		if evidence != nil {
			document["authentication_evidence"] = evidence
			document["authentication_witness"] = evidence["witness"]
		}
	}
	open := "open"
	questions, err := q.Store.Questions(ctx, &id, &open)
	if err != nil {
		return ports.StatusView{}, err
	}
	pending := make([]map[string]any, 0, len(questions))
	for _, question := range questions {
		if record.Equal(question.RunID, runID(run)) {
			pending = append(pending, presentation.InboxRow(question))
		}
	}
	document["pending"] = pending
	notices, err := q.Store.NoticeHistory(ctx, id)
	if err != nil {
		return ports.StatusView{}, err
	}
	delivery := make([]map[string]any, 0, len(notices))
	var completion any
	for _, n := range notices {
		var reason any
		if n.Reason != nil {
			switch *n.Reason {
			case ports.TaskFailureMuted, "REPOSITORY_MUTED", "NOTIFICATIONS_DISABLED", "INVALID_NOTICE_TARGET", "QUESTION_NOT_OPEN",
				"WATCHDOG_ALERT_INACTIVE", "PROGRESS_RUN_INACTIVE", "PROGRESS_WINDOW_EXPIRED", "PARENT_TASK_NOT_COMPLETED", "PARENT_EXCEPTION_INACTIVE":
				reason = *n.Reason
			default:
				reason = "DELIVERY_FAILED"
				if n.State == ports.NoticeUnknown {
					reason = "DELIVERY_UNCONFIRMED"
				}
			}
		}
		delivery = append(delivery, map[string]any{"id": n.ID, "kind": n.Kind, "state": n.State, "error": reason})
		if n.Kind == ports.NoticeCompletion {
			completion = n.State
		}
	}
	document["delivery"] = delivery
	var sessionVerified *bool
	if row.Origin.Kind == "codex" && row.Origin.SessionID != nil {
		verified, verifyErr := verifyCodexSession(ctx, privateHome("CODEX_HOME", ".codex"), *row.Origin.SessionID)
		if verifyErr == nil {
			sessionVerified = &verified
		}
	}
	document["completion_notification"] = map[string]any{"origin": row.Origin.Kind, "state": completion, "session_verified": sessionVerified}
	document["worktree_state"] = row.WorktreeState
	if req.IncludeRecovery && run != nil {
		recovery, err := q.Store.RecoveryEvidence(ctx, id, run.Binding.RunID)
		if err != nil {
			return ports.StatusView{}, err
		}
		if len(recovery) != 0 {
			document["recovery"] = recovery
		}
	}
	review, panel, err := q.Store.StatusReviews(ctx, row, runID(run))
	if err != nil {
		return ports.StatusView{}, err
	}
	if len(review) != 0 {
		document["review"] = review
	}
	if len(panel) != 0 {
		document["review_panel"] = panel
	}
	history, repeated, err := q.Store.StatusHistory(ctx, row)
	if err != nil {
		return ports.StatusView{}, err
	}
	document["run_history"] = history
	document["repeated_worker_timeout"] = repeated
	document["execution_uncertainty"] = uncertainty
	document["spec_sha256"] = row.Spec.Digest
	document["reviewer_configured"] = row.Reviewer != nil
	document["commit_on_completion"] = row.Spec.Contract.CommitOnCompletion
	if row.Product != nil && row.Product.Run.Task.ID == id &&
		record.Equal(row.Product.Run.Task.Generation, row.Summary.Task.Generation) {
		product := map[string]any{"product_id": row.Product.ID, "run_id": row.Product.Run.RunID,
			"commit": row.Product.Commit, "tree": row.Product.Tree, "checks_sha256": row.Product.ChecksSHA256}
		if row.Product.InputRevision != nil && *row.Product.InputRevision >= 0 &&
			row.Product.InputSHA256 != nil && contract.ValidSHA(*row.Product.InputSHA256) {
			product["task_input"] = map[string]any{"revision": *row.Product.InputRevision, "sha256": *row.Product.InputSHA256}
		}
		document["product"] = product
	}
	if row.Summary.Task.Kind == ports.StandaloneTask {
		if o := task.ProductDecision(row, runID(run)); o != nil {
			raw, err := json.Marshal(o)
			if err != nil {
				return ports.StatusView{}, err
			}
			view.AcceptanceOccurrence = o
			document["acceptance_occurrence"] = json.RawMessage(raw)
		}
	}
	if row.Acceptance != nil && row.Acceptance.Task.ID == id &&
		record.Equal(row.Acceptance.Task.Generation, row.Summary.Task.Generation) {
		if row.LegacyAdvisoryCompletion {
			saved, err := record.Decode[record.Object](string(row.Acceptance.Detail))
			if err != nil {
				return ports.StatusView{}, err
			}
			legacy := make(record.Object)
			for _, key := range []string{"disposition", "criteria", "product_id", "base_commit", "run_id", "attachment_sha256", "receipt_id", "recorded_at"} {
				if value, ok := saved[key]; ok {
					legacy[key] = value
				}
			}
			document["legacy_acceptance"] = legacy
			document["acceptance"] = map[string]string{"disposition": "not_recorded"}
		} else {
			document["acceptance"] = map[string]any{"state": row.Acceptance.State, "run_id": row.Acceptance.RunID}
		}
	}
	runtimeReport, err := q.Store.RuntimeEvidence(ctx, id, ports.EvidenceRuntime, 0, 20)
	if err != nil {
		return ports.StatusView{}, err
	}
	document["runtime_evidence"] = runtimeReport
	current, currentRun, err := q.Store.WatchdogTarget(ctx, id)
	if err != nil {
		return ports.StatusView{}, err
	}
	if current.Revision != row.Revision || !record.Equal(runID(currentRun), runID(run)) ||
		!record.Equal(current.Summary.Task.Generation, row.Summary.Task.Generation) {
		return ports.StatusView{}, contract.Error(ports.ErrBindingChanged, &id)
	}
	view.Document, err = contract.Encode(document)
	if err != nil {
		return ports.StatusView{}, err
	}
	facts := task.StatusFacts{Task: view.Task, RunID: runID(view.Run), ReportedState: view.Execution.Explanation.State,
		HasExecution: view.Run != nil, Current: true, Source: view.Execution.Source, ObservedAt: view.Execution.At, Inputs: view.Execution.Inputs,
		Criteria: view.Criteria}
	view.Execution.Explanation = task.Explain(facts).Explanation
	return view, nil
}

// readTarget resolves parent selectors through the durable parent authority.
func (q *LocalQueries) readTarget(ctx context.Context, c ports.Caller, op ports.Operation, target ports.TaskTarget, section string) (ports.TaskBinding, *ports.ParentSnapshot, *ports.ChildSnapshot, error) {
	scope, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Task: &target})
	if err != nil {
		return ports.TaskBinding{}, nil, nil, err
	}
	if scope.Task == nil {
		return ports.TaskBinding{}, nil, nil, contract.Error(ports.ErrNotFound, &target.TaskID)
	}
	if scope.Task.Kind == ports.StandaloneTask {
		return *scope.Task, nil, nil, nil
	}
	if q.Parent == nil {
		return ports.TaskBinding{}, nil, nil, contract.Error(ports.ErrParentTaskControl, &target.TaskID)
	}
	p, child, err := q.Parent.Service.Target(ctx, c, op, target, section)
	if err != nil {
		return ports.TaskBinding{}, nil, nil, err
	}
	if child != nil {
		return child.Task, &p, child, nil
	}
	return p.Task, &p, nil, nil
}

func (q *LocalQueries) Diff(ctx context.Context, c ports.Caller, req ports.DiffRequest) (ports.DiffView, error) {
	binding, _, child, err := q.readTarget(ctx, c, ports.OpDiff, req.Target, "")
	if err != nil {
		return ports.DiffView{}, err
	}
	if req.Attempt != nil {
		row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
		if err != nil {
			return ports.DiffView{}, err
		}
		return q.attemptDiff(ctx, binding, row, attemptProductRun(run, child), *req.Attempt, req.Stat)
	}
	if q.Git == nil {
		return ports.DiffView{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	row, err := q.Store.Task(ctx, binding.ID)
	if err != nil {
		return ports.DiffView{}, err
	}
	if row.Worktree == nil {
		return ports.DiffView{}, contract.Error(ports.ErrNotFound, &binding.ID)
	}
	return q.readDiff(ctx, binding, row, !req.Stat)
}

func (q *LocalQueries) readDiff(ctx context.Context, binding ports.TaskBinding, row ports.TaskRecord, patch bool) (ports.DiffView, error) {
	wt := record.BoundWorktree(binding, *row.Worktree)
	if binding.ParentID != nil && row.WorktreeState == "removed" && row.Product != nil && row.Product.RetainedCommit != nil {
		return q.Git.DiffRetained(ctx, wt, *row.Product.RetainedCommit, patch)
	}
	return q.Git.Diff(ctx, wt, patch)
}

func (q *LocalQueries) requirementProduct(ctx context.Context, row ports.TaskRecord, run *ports.RunRecord) *ports.RequirementProduct {
	member := row.Summary.Task
	p := row.Product
	checkFailed := row.Summary.State == "blocked" && row.Summary.Blocker != nil && *row.Summary.Blocker == "CHECKS_FAILED"
	failedRecheck := checkFailed && run != nil && run.Kind == ports.RunRecheck
	if q.Git == nil || row.Worktree == nil || row.Stop || row.LegacyAdvisoryCompletion ||
		(member.Kind != ports.ChildTask && member.Kind != ports.FinalTask) || member.ParentID == nil ||
		run == nil || run.State != ports.RunSettled || run.Stop || run.Outcome == nil ||
		(!checkFailed && (row.Summary.State != "completed" || *run.Outcome != "completed")) ||
		p == nil || p.Base != row.Spec.Base || (p.Run.RunID != run.Binding.RunID && !failedRecheck) {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wt, err := q.Git.Verify(call, record.BoundWorktree(member, *row.Worktree))
	if err != nil || wt.Head == nil {
		return nil
	}
	current, err := q.Git.Snapshot(call, wt)
	if err != nil || current.ID != p.ID {
		return nil
	}
	witness := &ports.RequirementProduct{ID: p.ID, Base: p.Base, Head: *wt.Head, SpecSHA: row.Spec.Digest, FailedRecheck: failedRecheck}
	if p.InputRevision != nil {
		witness.InputRevision = *p.InputRevision
	}
	if checkFailed && member.Kind == ports.FinalTask {
		witness.HeadTree, _ = q.Git.MatchingHeadTree(call, wt)
	}
	return witness
}

func (q *LocalQueries) Trace(ctx context.Context, c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	binding, _, child, err := q.readTarget(ctx, c, ports.OpTrace, req.Target, "")
	if err != nil {
		return ports.TraceView{}, err
	}
	if req.Timeline != nil {
		return q.timelineTrace(ctx, c, binding, binding.ID, req)
	}
	row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
	if err != nil {
		return ports.TraceView{}, err
	}
	view, err := q.trace(ctx, req, row, run)
	if child != nil {
		view.Member = &binding
	}
	return view, err
}

func (q *LocalQueries) trace(ctx context.Context, req ports.TraceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.TraceView, error) {
	view, err := task.ReadTrace(ctx, q.Store, row.Summary.Task.ID, req.Cursor, req.Limit)
	if err != nil {
		return view, err
	}
	for i := range view.Events {
		event := &view.Events[i]
		switch event.Kind {
		case "worker_finished":
			event.Detail = record.StripWorkerBlockerDetail(event.Detail)
		case "task_input_snapshot", "task_input_offer", "native_input_ack", "native_input_offered", "native_input_rejected", "native_input_reconciled",
			"worker_input_provided", "task_input_covered":
			if req.InputReceipts {
				event.Detail = presentation.InputReceiptDetail(*event)
			} else {
				event.Detail = nil
			}
		case ports.CheckExecutionStartedEvent, "worker_dispatch_open", "worker_handoff", "dependency_manifest", "native_input_grant", "runtime_incident",
			ports.WorktreeArchiveIntentEvent, ports.WorktreeArchivedEvent, ports.WorktreeRestoreIntentEvent, ports.WorktreeRestoredEvent:
			// These internal records can contain private paths, inputs or
			// provider metadata. Publish only the event reference in trace.
			event.Detail = nil
		}
	}
	if run != nil {
		view.RunID = &run.Binding.RunID
		if req.InputReceipts {
			return view, nil
		}
		progress, handoff, err := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return ports.TraceView{}, err
		}
		view.Execution = &ports.ExecutionView{Policy: ports.ObserverOnly, Inputs: progress, Handoff: handoff}
	}
	return view, nil
}

func (q *LocalQueries) Reviews(ctx context.Context, c ports.Caller, req ports.ReviewsRequest) (ports.ReviewPage, error) {
	binding, _, _, err := q.readTarget(ctx, c, ports.OpReviews, req.Target, "")
	if err != nil {
		return ports.ReviewPage{}, err
	}
	return q.Store.ReadReviews(ctx, binding.ID, req)
}

func (q *LocalQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	var section ports.EvidenceSection
	if req.Section != nil {
		section = *req.Section
	}
	binding, parent, child, err := q.readTarget(ctx, c, ports.OpEvidence, req.Target, string(section))
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if req.Timeline != nil {
		return q.timelineEvidence(ctx, c, binding, binding.ID, req)
	}
	if section == ports.EvidenceDelivery && (binding.Kind != ports.StandaloneTask || req.Target.ChildTaskID != nil) {
		return ports.EvidenceView{}, contract.Error(ports.ErrNotFound, nil)
	}
	if req.RunEnvironment != nil && parent != nil && child == nil {
		return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &binding.ID)
	}
	if parent != nil && child == nil {
		if section == ports.EvidenceSpec && req.ParentSpecOnly {
			return presentation.New().SpecEvidence(binding, parent.Definition.Spec, parent.Definition.Digest)
		}
		if section == ports.EvidenceChecks || section == ports.EvidenceUsage || section == ports.EvidenceIncidents || section == ports.EvidenceRunUsage || section == ports.EvidenceTimeline {
			return ports.EvidenceView{}, contract.Error(ports.ErrParentTaskControl, &binding.ID)
		}
		if section == "" || section == ports.EvidenceManifest {
			doc, err := contract.Encode(presentation.New().ParentSnapshot(parent))
			return ports.EvidenceView{Target: binding, Section: ports.EvidenceManifest, Document: doc}, err
		}
		if section == ports.EvidenceRuntime {
			members := make([]presentation.MemberRuntimeEvidence, 0, len(parent.Children)+1)
			for _, member := range append(slices.Clone(parent.Children), parent.Final) {
				evidence := presentation.MemberRuntimeEvidence{Task: member.Task.ID, Final: member.Task.Kind == ports.FinalTask}
				if member.RunID != nil {
					raw, err := q.Store.RuntimeEvidence(ctx, member.Task.ID, section, 0, 20)
					if err != nil {
						return ports.EvidenceView{}, err
					}
					evidence.Document = raw
				}
				members = append(members, evidence)
			}
			doc, err := contract.Encode(presentation.ParentRuntimeEvidence(binding.ID, members))
			return ports.EvidenceView{Target: binding, Section: section, Document: doc}, err
		}
	}
	if section == ports.EvidenceVersionDiff {
		if child == nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrTaskControlUnsupported, &binding.ID)
		}
		return q.acceptanceDelta(ctx, binding, *child)
	}
	if child != nil && (section == "" || section == ports.EvidenceManifest || section == ports.EvidenceHistory || section == ports.EvidenceSpec) {
		switch section {
		case "", ports.EvidenceManifest, ports.EvidenceSpec:
			member := *child
			member.Task = binding
			member.Task.Repository = q.publicRepository(ctx, c, binding.Repository)
			return presentation.New().MemberEvidence(parent, member, section)
		case ports.EvidenceHistory:
			return presentation.MemberHistory(binding, *child, req)
		}
	}
	row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
	if err != nil {
		return ports.EvidenceView{}, err
	}
	if req.RunEnvironment != nil {
		expected := runID(run)
		if child != nil {
			expected = child.RunID
		}
		return q.runEnvironment(ctx, req, binding, row, run, expected)
	}
	if section == ports.EvidenceChecks && req.CheckID == "" && child != nil &&
		(!record.Equal(runID(run), child.RunID) || !record.Equal(row.Summary.Task.Generation, &child.Generation) ||
			!record.Equal(row.Summary.Task.ParentID, child.Task.ParentID)) {
		return ports.EvidenceView{}, contract.Error(ports.ErrBindingChanged, &binding.ID)
	}
	if section == ports.EvidenceDiff && req.Attempt != nil {
		return q.attemptDiffEvidence(ctx, binding, row, attemptProductRun(run, child), req)
	}
	// Read evidence with the stored run binding and present the authorized target.
	view, err := q.evidence(ctx, req, row, run)
	view.Target = binding
	if child != nil && (!record.Equal(runID(run), child.RunID) ||
		!record.Equal(row.Summary.Task.Generation, &child.Generation) || !record.Equal(row.Summary.Task.ParentID, child.Task.ParentID)) {
		view.Environment = nil
	}
	return view, err
}

func (q *LocalQueries) evidence(ctx context.Context, req ports.EvidenceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.EvidenceView, error) {
	section := ports.EvidenceSpec
	if req.Section != nil {
		section = *req.Section
	}
	view := ports.EvidenceView{Target: row.Summary.Task, Section: section}
	switch section {
	case ports.EvidenceDelivery:
		if row.Summary.Task.Kind != ports.StandaloneTask || req.Target.ChildTaskID != nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrNotFound, nil)
		}
		facts, err := q.Store.StandaloneDeliveryFacts(ctx, row.Summary.Task, req.Run)
		if err != nil {
			return view, err
		}
		if facts.Run != nil {
			for _, c := range row.Spec.Contract.Acceptance {
				if c.Kind == ports.CommandCriterion {
					facts.Run.Criteria = append(facts.Run.Criteria, ports.DeliveryCriterion{ID: c.ID, Description: c.Description})
				}
			}
		}
		view.Document, err = json.Marshal(facts)
		return view, err
	case ports.EvidenceChecks:
		var err error
		view.Document, err = q.checkEvidence(ctx, req, row, run)
		return view, err
	case ports.EvidenceRunUsage, ports.EvidenceTimeline:
		cursor, limit := int64(0), 20
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.Limit != nil {
			limit = *req.Limit
		}
		var data any
		var err error
		if section == ports.EvidenceRunUsage {
			agent := row.Spec.Contract.Agent
			if agent.Model == nil {
				agent.Model = row.Spec.Contract.LegacyModel
			}
			if row.Summary.Task.Kind == ports.FinalTask {
				agent = ports.AgentSelection{}
			}
			data, err = q.Store.RunUsage(ctx, row.Summary.Task.ID, agent, req.Run, cursor, limit)
		} else {
			data, err = q.Store.ExecutionTimeline(ctx, row.Summary.Task.ID, cursor, limit)
		}
		if err != nil {
			return view, err
		}
		view.Document, err = json.Marshal(data)
		return view, err
	case ports.EvidenceSpec:
		return presentation.New().SpecEvidence(row.Summary.Task, row.Spec, row.Spec.Digest)
	case ports.EvidenceAttempts:
		var cursor int64
		limit := 20
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.Limit != nil {
			limit = *req.Limit
		}
		list, err := q.Store.AttemptList(ctx, row.Summary.Task.ID, cursor, limit)
		if err != nil {
			return view, err
		}
		view.Document, err = json.Marshal(list)
		return view, err
	case ports.EvidenceDiff:
		if req.Attempt != nil {
			return q.attemptDiffEvidence(ctx, row.Summary.Task, row, run, req)
		}
		if row.Worktree == nil {
			return view, contract.Error(ports.ErrNotFound, &row.Summary.Task.ID)
		}
		diff, err := q.Git.Diff(ctx, *row.Worktree, !req.Stat)
		if err != nil {
			return view, err
		}
		view.Document, err = contract.Encode(presentation.New().Diff(diff, row.Summary.Task.ID))
		return view, err
	case ports.EvidenceReviews:
		reviews, err := q.Store.ReadReviews(ctx, row.Summary.Task.ID, ports.ReviewsRequest{
			Page: ports.InputPage{Cursor: req.Cursor, Limit: req.Limit}, GroupID: req.GroupID,
			ReviewID: req.ReviewID, MemberID: req.MemberID, Section: req.ReviewSection,
		})
		if err != nil {
			return view, err
		}
		view.Document, err = contract.Encode(presentation.New().Reviews(reviews))
		return view, err
	case ports.EvidenceRuntime, ports.EvidenceUsage, ports.EvidenceIncidents:
		cursor, limit := int64(0), 20
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		if req.Limit != nil {
			limit = *req.Limit
		}
		var err error
		view.Document, err = q.Store.RuntimeEvidence(ctx, row.Summary.Task.ID, section, cursor, limit)
		return view, err
	case ports.EvidenceExecution:
		if run == nil {
			return view, nil
		}
		inputs, handoff, environment, err := runtime.ReadExecutionView(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return view, err
		}
		view.Environment = environment
		view.Document, _ = contract.Encode(presentation.ExecutionEvidence(run.Binding.RunID, inputs, handoff))
	default:
		if section == ports.EvidenceTrace {
			var cursor *ports.EventID
			if req.Cursor != nil {
				id := ports.EventID(*req.Cursor)
				cursor = &id
			}
			trace, err := q.trace(ctx, ports.TraceRequest{Cursor: cursor, Limit: req.Limit}, row, run)
			if err != nil {
				return view, err
			}
			view.Document, err = contract.Encode(presentation.New().Trace(trace))
			return view, err
		}
		return view, contract.Error(ports.ErrUnsupportedCapability, &row.Summary.Task.ID)
	}
	return view, nil
}

func (q *LocalQueries) Inbox(ctx context.Context, c ports.Caller, req ports.InboxRequest) (ports.Page[ports.Question], error) {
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

func (q *LocalQueries) Binding(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.AgentBinding, error) {
	if err := q.authorize(ctx, c, ports.OpBinding, &ports.TaskTarget{TaskID: id}, nil); err != nil {
		return ports.AgentBinding{}, err
	}
	row, err := q.Store.Task(ctx, id)
	if err != nil {
		return ports.AgentBinding{}, err
	}
	return ports.AgentBinding{TaskID: id, Worker: row.Spec.Contract.Agent, Reviewer: row.Reviewer, Origin: row.Origin}, nil
}

func (q *LocalQueries) RuntimeStatus(ctx context.Context, c ports.Caller) (ports.RuntimeReport, error) {
	if err := q.authorize(ctx, c, ports.OpRuntimeStatus, nil, nil); err != nil {
		return ports.RuntimeReport{}, err
	}
	draining, err := q.Store.IsDraining(ctx)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	observer, err := q.Layout.ObserverStatus(ctx)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	report := ports.RuntimeReport{
		Runtime: ports.RuntimeInstance{Declaration: ports.RuntimeDeclaration{
			Role: "reporting_code", Version: Version, Schema: ports.LocalSchemaVersion,
			Handover: ports.RuntimeHandoverVersion, Policy: ports.ObserverOnly,
		}},
		Draining: draining, Observer: &observer, ActiveRuns: []ports.RunRecord{},
		Unresolved: []ports.Incident{}, PendingCommands: []ports.CommandRecord{},
	}
	rows, err := q.Store.Tasks(ctx, nil)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	for _, row := range rows {
		id := row.Summary.Task.ID
		if c.Origin != ports.OriginCLI {
			principal, ok := auth.PrincipalFromContext(ctx)
			if !ok || !principal.HasScope(ports.OpRuntimeStatus) || !(LocalTrust{Repos: q.Repos, WorkspaceDir: q.App.WorkspaceDir}).visibleTask(row.Summary.Task, principal) {
				continue
			}
		}
		run, owner, incident, err := q.Store.RuntimeTask(ctx, id)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		if incident != nil {
			report.Unresolved = append(report.Unresolved, *incident)
		}
		if run == nil {
			continue
		}
		report.ActiveRuns = append(report.ActiveRuns, *run)
		if owner != nil {
			obs, err := (platform.Inspector{}).Inspect(ctx, *owner.Process)
			owner.Current = err == nil && obs.Disposition == ports.ProcessLive && obs.Identity == *owner.Process
			if owner.Current && owner.Declaration.Version != "" {
				owner.State = ports.ObservationWitnessed
			}
			report.RunOwners = append(report.RunOwners, ports.RuntimeRunOwner{TaskID: id, RunID: run.Binding.RunID, Runtime: *owner})
		}
	}
	// Host-wide journals can include unbound requests or cluster task IDs.
	// Their inventory is only available to the local operator.
	if c == auth.LocalCaller() {
		journal, ok := q.App.Journal.(*sqlite.Requests)
		if !ok || journal == nil {
			return ports.RuntimeReport{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		requests, err := journal.UnresolvedRequests(ctx)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		report.Unresolved = append(report.Unresolved, requests...)
		if _, err := os.Stat(q.Layout.NodeJournalDB); err == nil {
			node, err := sqlite.OpenNode(ctx, q.Layout.NodeJournalDB, nil, true)
			if err != nil {
				return ports.RuntimeReport{}, err
			}
			defer node.Close()
			commands, err := node.PendingCommands(ctx)
			if err != nil {
				return ports.RuntimeReport{}, err
			}
			report.PendingCommands = append(report.PendingCommands, commands...)
		} else if !os.IsNotExist(err) {
			return ports.RuntimeReport{}, err
		}
	}
	return report, nil
}

func (q *LocalQueries) Nodes(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
	if err := q.authorize(ctx, c, ports.OpNodes, nil, nil); err != nil {
		return nil, err
	}
	return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
}

func (q *LocalQueries) Artifact(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.ArtifactManifest, error) {
	if err := q.authorize(ctx, c, ports.OpArtifact, &ports.TaskTarget{TaskID: id}, nil); err != nil {
		return ports.ArtifactManifest{}, err
	}
	row, err := q.Store.Task(ctx, id)
	if err != nil {
		return ports.ArtifactManifest{}, err
	}
	if !contract.IsWorkspace(q.App.WorkspaceDir, row.Summary.Task.Repository) || q.App.NodeStore {
		return ports.ArtifactManifest{}, contract.Error(ports.ErrUnsupportedCapability, &id)
	}
	return (&RuntimeHost{App: q.App, Queries: q}).exportArtifact(ctx, row.Summary.Task, id)
}

func (q *LocalQueries) ArtifactRead(ctx context.Context, c ports.Caller, req ports.ArtifactReadRequest) (ports.ArtifactChunk, error) {
	if err := q.authorize(ctx, c, ports.OpArtifactRead, &ports.TaskTarget{TaskID: req.TaskID}, nil); err != nil {
		return ports.ArtifactChunk{}, err
	}
	row, err := q.Store.Task(ctx, req.TaskID)
	if err != nil {
		return ports.ArtifactChunk{}, err
	}
	if !contract.IsWorkspace(q.App.WorkspaceDir, row.Summary.Task.Repository) || q.App.NodeStore {
		return ports.ArtifactChunk{}, contract.Error(ports.ErrUnsupportedCapability, &req.TaskID)
	}
	return q.Git.ReadArtifact(ctx, req)
}

func (q *LocalQueries) Health(ctx context.Context, c ports.Caller) (ports.HealthView, error) {
	if _, err := q.Store.IsDraining(ctx); err != nil {
		return ports.HealthView{}, err
	}
	return ports.HealthView{Authority: ports.LocalAuthority, Schema: ptr(ports.LocalSchemaVersion), Database: "sqlite", Status: "ready"}, nil
}

func runID(r *ports.RunRecord) *ports.RunID {
	if r == nil {
		return nil
	}
	id := r.Binding.RunID
	return &id
}

func ptr[T any](v T) *T { return &v }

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
