package host

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// LocalQueries completes TaskQueries for standalone local authority. Parent and
// cluster projections remain on their respective TaskCommands backends.
type LocalQueries struct {
	App     *application.Local
	Parent  *application.ParentCommands
	Store   *sqlite.Local
	Git     *gitops.Repository
	Repos   map[ports.RepoAlias]ports.Repository
	Auth    ports.Authorizer
	Runtime string
	Layout  Layout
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
			for _, ch := range append(slices.Clone(p.Children), p.Final) {
				if err := appendTask(ports.TaskSummary{Task: ch.Task, State: ports.TaskState(ch.State), Updated: p.Updated}); err != nil {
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
				return ports.StatusView{Task: ports.TaskSummary{Task: p.Task, State: p.Status, Updated: p.Updated}, Parent: &p,
					Execution: ports.ExecutionView{Policy: ports.ObserverOnly, Source: "local_parent"}}, nil
			}
			row, active, err := q.Store.WatchdogTarget(ctx, ch.Task.ID)
			if err != nil {
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrNotFound {
					return ports.StatusView{}, err
				}
				return ports.StatusView{Task: ports.TaskSummary{Task: ch.Task, State: ports.TaskState(ch.State), Updated: p.Updated}}, nil
			}
			view, err := q.status(ctx, req, row, active)
			view.Task.Task = ch.Task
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
	return q.status(ctx, req, row, active)
}

func (q *LocalQueries) status(ctx context.Context, req ports.StatusRequest, row ports.TaskRecord, active *ports.RunRecord) (ports.StatusView, error) {
	view := ports.StatusView{Task: row.Summary}
	view.Execution.Policy = ports.ObserverOnly
	view.Execution.Source = "local_task"
	view.Execution.Current = true
	view.Execution.Activity = ports.ObservationUnknown
	run := active
	if run != nil {
		view.Run = run
		at := runtime.ActivityAt(q.Runtime, row.Summary.Task.ID, run.Binding.RunID)
		view.Execution.At = at
		if run.State == ports.RunRunning {
			view.Execution.Explanation.State = "active"
		} else {
			view.Execution.Explanation.State = string(run.State)
		}
		inputs, handoff, err := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return ports.StatusView{}, err
		}
		view.Execution.Inputs = inputs
		view.Execution.Handoff = handoff
		if handoff != nil {
			bound := *run
			bound.Binding.Attempt = handoff.Binding.Attempt
			view.Run = &bound
		}
	} else {
		view.Execution.Explanation.State = string(row.Summary.State)
	}
	checks, criteria, err := q.Store.VerificationSnapshot(ctx, row.Summary.Task, req.CheckHistory)
	if err != nil {
		return ports.StatusView{}, err
	}
	view.Checks, view.Criteria = checks, criteria
	sample, alerts, sampleErr := q.Store.ReadWatchdog(ctx, row.Summary.Task.ID)
	service, watchErr := q.Layout.ObserverStatus(ctx)
	observerView := presentation.Watchdog(row, run, sample, alerts, service, time.Now())
	if sampleErr != nil || watchErr != nil {
		observerView = map[string]any{"state": "unavailable", "alerts": []any{},
			"observation": map[string]any{"state": "observer_unavailable", "current": false}}
	}
	view.Document, _ = contract.Encode(map[string]any{"legacy_advisory_completion": row.LegacyAdvisoryCompletion, "watchdog": observerView})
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
	binding, _, _, err := q.readTarget(ctx, c, ports.OpDiff, req.Target, "")
	if err != nil {
		return ports.DiffView{}, err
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
	return q.Git.Diff(ctx, *row.Worktree, !req.Stat)
}

func (q *LocalQueries) Trace(ctx context.Context, c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	binding, _, _, err := q.readTarget(ctx, c, ports.OpTrace, req.Target, "")
	if err != nil {
		return ports.TraceView{}, err
	}
	row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
	if err != nil {
		return ports.TraceView{}, err
	}
	return q.trace(ctx, req, row, run)
}

func (q *LocalQueries) trace(ctx context.Context, req ports.TraceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.TraceView, error) {
	view, err := task.ReadTrace(ctx, q.Store, row.Summary.Task.ID, req.Cursor, req.Limit)
	if err != nil {
		return view, err
	}
	for i := range view.Events {
		event := &view.Events[i]
		switch event.Kind {
		case "worker_handoff", "worker_dispatch_open", "dependency_manifest", "task_input_snapshot", "task_input_offer", "native_input_ack", "native_input_grant", "native_input_offered", "runtime_incident":
			// These internal records can contain private paths, inputs or
			// provider metadata. Publish only the event reference in trace.
			event.Detail = nil
		}
	}
	if run != nil {
		progress, handoff, err := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return ports.TraceView{}, err
		}
		view.RunID = &run.Binding.RunID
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
	if parent != nil && child == nil {
		if section == ports.EvidenceUsage || section == ports.EvidenceIncidents {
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
	if child != nil && (section == "" || section == ports.EvidenceManifest || section == ports.EvidenceHistory || section == ports.EvidenceSpec) {
		view := ports.EvidenceView{Target: binding, Section: section}
		switch section {
		case "", ports.EvidenceManifest:
			view.Section = ports.EvidenceManifest
			if child.Manifest != nil {
				view.Document = child.Manifest.Document
			}
		case ports.EvidenceHistory:
			fields := record.Get[record.Object](record.Object{"child": child.Document}, "child")
			history := record.Get[[]ports.JSONDocument](fields, "history")
			cursor, limit := int64(0), 5
			if req.Cursor != nil {
				cursor = *req.Cursor
			}
			if req.Limit != nil {
				limit = *req.Limit
			}
			if cursor < 0 || limit <= 0 {
				return view, contract.Error(ports.ErrUsage, &binding.ID)
			}
			start := int(min(cursor, int64(len(history))))
			end := start + min(limit, len(history)-start)
			var next *int
			if end < len(history) {
				next = &end
			}
			view.Document, err = contract.Encode(map[string]any{"items": history[start:end], "next_cursor": next})
		case ports.EvidenceSpec:
			definition := task.FinalDefinition(parent.Definition)
			for _, candidate := range parent.Definition.Children {
				if candidate.Name == child.Task.ChildName {
					definition = candidate
					break
				}
			}
			view.Document = definition.Spec.Document
		}
		return view, err
	}
	row, run, err := q.Store.WatchdogTarget(ctx, binding.ID)
	if err != nil {
		return ports.EvidenceView{}, err
	}
	return q.evidence(ctx, req, row, run)
}

func (q *LocalQueries) evidence(ctx context.Context, req ports.EvidenceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.EvidenceView, error) {
	section := ports.EvidenceSpec
	if req.Section != nil {
		section = *req.Section
	}
	view := ports.EvidenceView{Target: row.Summary.Task, Section: section}
	switch section {
	case ports.EvidenceSpec:
		raw, _ := contract.Encode(row.Spec)
		view.Document = raw
	case ports.EvidenceDiff:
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
		inputs, handoff, err := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return view, err
		}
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
	if child != nil {
		if child.RunID == nil {
			return q.inbox(ctx, nil, req.Page)
		}
		return q.inbox(ctx, []ports.TaskID{child.Task.ID}, req.Page)
	}
	ids := make([]ports.TaskID, 0, len(p.Children)+1)
	for _, member := range append(slices.Clone(p.Children), p.Final) {
		if member.RunID != nil {
			ids = append(ids, member.Task.ID)
		}
	}
	return q.inbox(ctx, ids, req.Page)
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
	return ports.AgentBinding{TaskID: id, Worker: row.Spec.Contract.Agent, Origin: row.Origin}, nil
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
		Draining: draining, Observer: &observer,
	}
	rows, err := q.Store.Tasks(ctx, nil)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	for _, row := range rows {
		id := row.Summary.Task.ID
		if c.Origin != ports.OriginCLI {
			principal, ok := auth.PrincipalFromContext(ctx)
			if !ok || !principal.HasScope(ports.OpRuntimeStatus) || !((LocalTrust{Repos: q.Repos}).visible(row.Summary.Task.Repository, principal)) {
				continue
			}
		}
		run, owner, err := q.Store.RuntimeRun(ctx, id)
		if err != nil {
			return ports.RuntimeReport{}, err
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
	return ports.ArtifactManifest{}, contract.Error(ports.ErrClusterTaskConfigRequired, &id)
}

func (q *LocalQueries) ArtifactRead(ctx context.Context, c ports.Caller, req ports.ArtifactReadRequest) (ports.ArtifactChunk, error) {
	if err := q.authorize(ctx, c, ports.OpArtifactRead, &ports.TaskTarget{TaskID: req.TaskID}, nil); err != nil {
		return ports.ArtifactChunk{}, err
	}
	return ports.ArtifactChunk{}, contract.Error(ports.ErrClusterTaskConfigRequired, &req.TaskID)
}

func (q *LocalQueries) Health(ctx context.Context, c ports.Caller) (ports.HealthView, error) {
	if _, err := q.Store.IsDraining(ctx); err != nil {
		return ports.HealthView{}, err
	}
	return ports.HealthView{Authority: ports.LocalAuthority, Schema: ptr(ports.LocalSchemaVersion), Database: "sqlite", Status: "ready"}, nil
}

func latestRun(ctx context.Context, rows ports.TaskRows, id ports.TaskID) (*ports.RunRecord, error) {
	runs, err := rows.Runs(ctx, id)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

func runID(r *ports.RunRecord) *ports.RunID {
	if r == nil {
		return nil
	}
	id := r.Binding.RunID
	return &id
}

func ptr[T any](v T) *T { return &v }

func (q *LocalQueries) inbox(ctx context.Context, ids []ports.TaskID, page ports.InputPage) (ports.Page[ports.Question], error) {
	var out ports.Page[ports.Question]
	open := "open"
	items := []ports.Question{}
	for _, id := range ids {
		rows, err := q.Store.Questions(ctx, &id, &open)
		if err != nil {
			return out, err
		}
		items = append(items, rows...)
	}
	slices.SortFunc(items, func(a, b ports.Question) int {
		if c := a.OpenedAt.Compare(b.OpenedAt); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	cursor, limit := int64(0), 20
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
