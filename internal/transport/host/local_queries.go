package host

import (
	"context"
	"os"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// LocalQueries completes TaskQueries for standalone local authority. Parent and
// cluster projections remain on their respective TaskCommands backends.
type LocalQueries struct {
	App     *application.Local
	Store   *sqlite.Local
	Git     *gitops.Repository
	Repos   map[ports.RepoAlias]ports.Repository
	Auth    ports.Authorizer
	Runtime string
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
		out = append(out, alias)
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
	row, err := q.Store.Task(ctx, req.Target.TaskID)
	if err != nil {
		return ports.StatusView{}, err
	}
	if row.Summary.Task.Kind != ports.StandaloneTask {
		return ports.StatusView{}, contract.Error(ports.ErrParentTaskControl, &req.Target.TaskID)
	}
	view := ports.StatusView{Task: row.Summary}
	view.Execution.Policy = ports.ObserverOnly
	view.Execution.Source = "local_task"
	view.Execution.Current = true
	view.Execution.Activity = ports.ObservationUnknown
	run, _ := latestRun(ctx, q.Store, row.Summary.Task.ID)
	if run != nil {
		view.Run = run
		at := runtime.ActivityAt(q.Runtime, row.Summary.Task.ID, run.Binding.RunID)
		view.Execution.At = at
		if run.State == ports.RunRunning {
			view.Execution.Explanation.State = "active"
		} else {
			view.Execution.Explanation.State = string(run.State)
		}
		inputs, handoff, _ := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		view.Execution.Inputs = inputs
		view.Execution.Handoff = handoff
	} else {
		view.Execution.Explanation.State = string(row.Summary.State)
	}
	if req.CheckHistory {
		checks, _ := q.Store.CheckHistory(ctx, row.Summary.Task.ID)
		view.Checks = checks
		if len(checks) > 0 {
			view.Criteria = task.CriterionEvidence(nil, task.CriterionFacts{
				TaskID: row.Summary.Task.ID, ProductID: productID(row), Base: row.Spec.Base, Checks: checks,
			})
		}
	}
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
	return task.ReadTrace(ctx, q.Store, req.Target.TaskID, req.Cursor, req.Limit)
}

func (q *LocalQueries) Reviews(ctx context.Context, c ports.Caller, req ports.ReviewsRequest) (ports.ReviewPage, error) {
	if err := q.authorize(ctx, c, ports.OpReviews, &req.Target, nil); err != nil {
		return ports.ReviewPage{}, err
	}
	return ports.ReviewPage{}, contract.Error(ports.ErrUnsupportedCapability, &req.Target.TaskID)
}

func (q *LocalQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	if err := q.authorize(ctx, c, ports.OpEvidence, &req.Target, nil); err != nil {
		return ports.EvidenceView{}, err
	}
	row, err := q.Store.Task(ctx, req.Target.TaskID)
	if err != nil {
		return ports.EvidenceView{}, err
	}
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
		run, err := latestRun(ctx, q.Store, row.Summary.Task.ID)
		if err != nil || run == nil {
			return view, err
		}
		inputs, handoff, err := runtime.ReadExecutionEvidence(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return view, err
		}
		view.Document, _ = contract.Encode(map[string]any{"run_id": run.Binding.RunID, "inputs": inputs, "handoff": handoff,
			"execution_policy": ports.ObserverOnly, "execution_deadline": nil})
	default:
		return view, contract.Error(ports.ErrUsage, &req.Target.TaskID)
	}
	return view, nil
}

func (q *LocalQueries) Inbox(ctx context.Context, c ports.Caller, req ports.InboxRequest) (ports.Page[ports.Question], error) {
	return q.App.Inbox(ctx, c, req)
}

func (q *LocalQueries) InputList(ctx context.Context, c ports.Caller, req ports.InputListRequest) (ports.InputListView, error) {
	return q.App.InputList(ctx, c, req)
}

func (q *LocalQueries) Receipts(ctx context.Context, c ports.Caller, req ports.ReceiptsRequest) (ports.ReceiptsView, error) {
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
	report := ports.RuntimeReport{Authority: ports.LocalAuthority, Database: "sqlite", Status: "ready",
		Schema: ptr(ports.LocalSchemaVersion)}
	if q.Runtime != "" {
		if _, err := os.Stat(q.Runtime); err == nil {
			report.Status = "ready"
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
	r, err := q.RuntimeStatus(ctx, c)
	if err != nil {
		return ports.HealthView{}, err
	}
	return ports.HealthView{Authority: r.Authority, Schema: r.Schema, Database: r.Database, Status: r.Status}, nil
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

func productID(row ports.TaskRecord) *ports.ProductID {
	if row.Product == nil {
		return nil
	}
	id := row.Product.ID
	return &id
}

func ptr[T any](v T) *T { return &v }
