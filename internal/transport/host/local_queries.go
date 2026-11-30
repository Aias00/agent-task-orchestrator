package host

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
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
	if err := q.authorize(ctx, c, ports.OpList, nil, req.Repo); err != nil {
		return ports.TaskList{}, err
	}
	var key *ports.RepoKey
	if req.Repo != nil {
		repo, ok := q.Repos[*req.Repo]
		if !ok {
			return ports.TaskList{}, contract.Error(ports.ErrNotFound, nil)
		}
		key = &repo.Key
	}
	rows, err := q.Store.Tasks(ctx, key)
	if err != nil {
		return ports.TaskList{}, err
	}
	visible := rows[:0]
	for _, row := range rows {
		id := row.Summary.Task.ID
		err := q.authorize(ctx, c, ports.OpList, &ports.TaskTarget{TaskID: id}, req.Repo)
		if err != nil {
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrNotFound {
				return ports.TaskList{}, err
			}
			continue
		}
		visible = append(visible, row)
	}
	rows = visible
	limit := 50
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > 200 {
		return ports.TaskList{}, contract.Error(ports.ErrUsage, nil)
	}
	start := 0
	if req.Cursor != nil {
		for i, row := range rows {
			if row.Summary.Task.ID == *req.Cursor {
				start = i + 1
				break
			}
		}
	}
	end := min(len(rows), start+limit)
	list := ports.TaskList{Tasks: make([]ports.TaskSummary, 0, end-start)}
	for _, row := range rows[start:end] {
		list.Tasks = append(list.Tasks, row.Summary)
	}
	if end < len(rows) {
		next := rows[end-1].Summary.Task.ID
		list.NextCursor, list.HasMore = &next, true
	}
	return list, nil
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

func (q *LocalQueries) Diff(ctx context.Context, c ports.Caller, req ports.DiffRequest) (ports.DiffView, error) {
	if err := q.authorize(ctx, c, ports.OpDiff, &req.Target, nil); err != nil {
		return ports.DiffView{}, err
	}
	if q.Git == nil {
		return ports.DiffView{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	row, err := q.Store.Task(ctx, req.Target.TaskID)
	if err != nil {
		return ports.DiffView{}, err
	}
	if row.Worktree == nil {
		return ports.DiffView{}, contract.Error(ports.ErrNotFound, &req.Target.TaskID)
	}
	return q.Git.Diff(ctx, *row.Worktree, !req.Stat)
}

func (q *LocalQueries) Trace(ctx context.Context, c ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	if err := q.authorize(ctx, c, ports.OpTrace, &req.Target, nil); err != nil {
		return ports.TraceView{}, err
	}
	row, run, err := q.Store.WatchdogTarget(ctx, req.Target.TaskID)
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
		case "worker_handoff", "worker_dispatch_open", "dependency_manifest", "task_input_snapshot", "task_input_offer", "native_input_ack", "native_input_grant", "native_input_offered":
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
	if err := q.authorize(ctx, c, ports.OpReviews, &req.Target, nil); err != nil {
		return ports.ReviewPage{}, err
	}
	return q.Store.ReadReviews(ctx, req.Target.TaskID, req)
}

func (q *LocalQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	if err := q.authorize(ctx, c, ports.OpEvidence, &req.Target, nil); err != nil {
		return ports.EvidenceView{}, err
	}
	row, run, err := q.Store.WatchdogTarget(ctx, req.Target.TaskID)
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
	return q.App.Inbox(ctx, c, req)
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
	return ports.RuntimeReport{
		Runtime: ports.RuntimeInstance{Declaration: ports.RuntimeDeclaration{
			Role: "local", Version: Version, Schema: ports.LocalSchemaVersion,
			Handover: ports.RuntimeHandoverVersion, Policy: string(ports.ObserverOnly),
		}},
		Draining: draining, Observer: &observer,
	}, nil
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
	_, err := q.RuntimeStatus(ctx, c)
	if err != nil {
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
