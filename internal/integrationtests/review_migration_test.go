package integrationtests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type fixtureWorkerFunc func(ports.WorkerRequest) ports.WorkerResult

func (f fixtureWorkerFunc) RunWorker(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
	return f(req), nil
}

type fixtureReviewFunc func(ports.ReviewRequest) ports.ReviewResult

func (f fixtureReviewFunc) RunReview(_ context.Context, req ports.ReviewRequest) (ports.ReviewResult, error) {
	return f(req), nil
}

type reviewRegression struct {
	*localFixture
	engine      runtime.Executor
	prep        ports.RunPreparation
	workerCalls int
	onWorker    fixtureWorkerFunc
	onReview    fixtureReviewFunc
	onCheck     func(ports.ExecRequest) int
}

func newReviewRegression(t *testing.T, reviewer map[string]any, guardrails map[string]any, workerOptions ...func(map[string]any)) *reviewRegression {
	t.Helper()
	return newPanelReviewRegression(t, reviewer, guardrails, false, false, workerOptions...)
}

func newPanelReviewRegression(t *testing.T, reviewer map[string]any, guardrails map[string]any, published, designDoc bool, workerOptions ...func(map[string]any)) *reviewRegression {
	t.Helper()
	f := newLocal(t)
	rr := &reviewRegression{localFixture: f}
	must(t, os.Mkdir(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
	must(t, os.WriteFile(filepath.Join(f.repo.Root, "app.py"), []byte("# fixture baseline\n"), 0600))
	readme := "# fixture\n"
	if designDoc {
		readme = "# Demo design\n"
	}
	must(t, os.WriteFile(filepath.Join(f.repo.Root, "README.md"), []byte(readme), 0600))
	git(f.repo.Root, "add", "app.py", "README.md")
	git(f.repo.Root, "commit", "-m", "fixture base")
	base := string(git(f.repo.Root, "rev-parse", "HEAD"))
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	raw := map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base, "worker_contract": map[string]any{
		"objective": "verify review settlement", "scope": "fixture", "authorization": "temporary files only", "max_attempts": 2,
		"acceptance": []map[string]any{{"id": "fixture", "kind": "command", "description": "fixture check", "checks": [][]string{{"fixture-check"}}}},
	}}
	if published {
		raw["worker_contract"].(map[string]any)["commit_on_completion"] = true
	}
	for _, apply := range workerOptions {
		apply(raw["worker_contract"].(map[string]any))
	}
	if reviewer != nil {
		raw["reviewer"] = reviewer
	}
	if guardrails != nil {
		raw["guardrails"] = guardrails
	}
	doc, err := contract.Encode(raw)
	must(t, err)
	spec, err := codec.NormalizeTask(f.ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: doc}})
	must(t, err)
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	repository := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"), CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	wt, err := repository.Create(f.ctx, binding, spec)
	must(t, err)
	rr.prep = ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: spec, Worktree: &wt}
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Reviewer: spec.Reviewer, Worktree: &wt}, Run: &rr.prep})
	must(t, err)
	rr.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte(fmt.Sprintf("# turn %d", rr.workerCalls)), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	rr.onReview = func(ports.ReviewRequest) ports.ReviewResult { return regressionVerdict("approve") }
	rr.onCheck = func(ports.ExecRequest) int { return 0 }
	adapter := fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult { return rr.onReview(req) })
	checks := verification.Checks{Tasks: f.store, Tx: f.store, Products: repository, Env: []string{}, Exec: fixtureExec(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		code := rr.onCheck(req)
		result := ports.ProcessResult{ExitCode: &code, Cleanup: ports.ProcessExited, Code: platform.OK}
		if code != 0 {
			result.Code = "PROCESS_ERROR"
		}
		return result, nil
	})}
	rr.engine = runtime.Executor{Rows: f.store, Runs: f.store, Publication: f.store, Material: f.store, Control: f.store, Verify: f.store, Proof: f.store, Inspector: f.process, Worktrees: repository, Products: repository,
		Locks: platform.Locks{}, Codec: codec, Checks: checks, Packages: verification.Packages{Git: repository, Exec: platform.Executor{}, Env: []string{}},
		Workers:   map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult { rr.workerCalls++; return rr.onWorker(req) })},
		Reviewers: map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: adapter, ports.ProviderClaude: adapter, ports.ProviderAGY: adapter},
		StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"), Redact: func(s string) string { return s }}
	return rr
}

func regressionVerdict(decision string, findings ...ports.Finding) ports.ReviewResult {
	return ports.ReviewResult{OK: true, Code: "OK", Verdict: &ports.ReviewVerdict{Verdict: decision, Summary: decision, Findings: findings,
		Assessments: &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: "pass", Summary: "Checked requirements"}, CodeQuality: ports.Assessment{Conclusion: "pass", Summary: "Checked quality"}}}}
}

func regressionFinding(id string) ports.Finding {
	return ports.Finding{ID: id, File: "app.py", Lines: "L1", Severity: "blocker", Category: "correctness", Title: "Fix condition", Evidence: "Wrong branch", RequiredFix: "Handle missing input"}
}

func (r *reviewRegression) run(t *testing.T, state ports.TaskState, reason ports.ErrorCode) ports.TaskRecord {
	t.Helper()
	must(t, r.engine.Execute(r.ctx, r.prep))
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	var got ports.ErrorCode
	if row.Summary.Blocker != nil {
		got = *row.Summary.Blocker
	}
	if row.Summary.State != state || got != reason {
		t.Fatalf("state %s/%s, want %s/%s", row.Summary.State, got, state, reason)
	}
	return row
}

func TestReviewExecutorRepairAndApprove(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 2}, nil)
	var calls []ports.ReviewRequest
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		calls = append(calls, req)
		if len(calls) == 1 {
			return regressionVerdict("request_changes", regressionFinding("F1"))
		}
		if !strings.Contains(req.Prompt, "Wrong branch") {
			t.Fatal("repair review lost initial findings")
		}
		return regressionVerdict("approve")
	}
	r.run(t, "completed", "")
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if len(calls) != 2 || r.workerCalls != 2 || len(history.Items) != 2 {
		t.Fatalf("expected two workers/reviews: %d/%d/%v", r.workerCalls, len(calls), history)
	}
	last := decode[map[string]any](t, history.Items[1])
	if last["verdict"] != "approve" || last["reviewer_kind"] != "claude" {
		t.Fatalf("missing final approval: %s", history.Items)
	}
}

func TestReviewExecutorMutationTripwire(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "agy"}}, nil)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		must(t, os.WriteFile(filepath.Join(req.Worktree, "rogue.txt"), []byte("rogue write"), 0600))
		return regressionVerdict("approve")
	}
	r.run(t, "blocked", "MUTATION_VIOLATION")
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if len(history.Items) != 0 {
		t.Fatal("mutable review published a verdict")
	}
}

func TestReviewExecutorStopBeatsWorkerBlock(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, Summary: "Synthetic worker block"}
	}
	r.engine.Runs = stopAtSettlement{r.store, func(out ports.RunOutcome) {
		if out.Reason == nil || *out.Reason != "WORKER_BLOCKED" {
			t.Fatalf("unexpected attempted settlement: %+v", out)
		}
		_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
		must(t, err)
	}}
	r.run(t, "stopped", "STOPPED")
	run, err := r.store.Run(r.ctx, r.prep.RunID)
	must(t, err)
	notices, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(notices) != 0 || run.State != ports.RunSettled || run.Outcome == nil || *run.Outcome != "stopped" {
		t.Fatalf("STOP lost: %+v", run)
	}
}

func (r *reviewRegression) prepareRecheck(t *testing.T) {
	t.Helper()
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	id, err := contract.NewID("run")
	must(t, err)
	r.prep.ExpectedRowRevision, r.prep.RunID, r.prep.Kind = row.Revision, ports.RunID(id), ports.RunRecheck
	r.prep.VerificationOnly = true
	_, err = r.store.PrepareRun(r.ctx, r.prep)
	must(t, err)
}

func TestReviewGuardrailsPrecedeHostChecksOnRunAndRecheck(t *testing.T) {
	rr := newReviewRegression(t, nil, map[string]any{"protected_paths": []string{"app.py"}}, func(c map[string]any) { c["max_attempts"] = 1 })
	rr.onCheck = func(ports.ExecRequest) int { t.Fatal("protected edit reached check"); return 0 }
	for i := range 2 {
		if i != 0 {
			rr.prepareRecheck(t)
		}
		row := rr.run(t, "blocked", ports.ErrGuardrailViolation)
		receipts, err := rr.store.CurrentChecks(rr.ctx, taskOne, &rr.prep.RunID)
		must(t, err)
		if len(receipts) != 0 || row.Product != nil {
			t.Fatalf("published protected edit: %v, %+v", receipts, row.Product)
		}
	}
	if rr.workerCalls != 1 {
		t.Fatal("recheck launched worker")
	}
}

func TestReviewStopDuringCheckSuppressesReceiptsAndProduct(t *testing.T) {
	rr := newReviewRegression(t, nil, nil)
	rr.onCheck = func(ports.ExecRequest) int {
		_, err := rr.store.RequestStop(rr.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &rr.prep.RunID})
		must(t, err)
		return 0
	}
	for i := range 2 {
		if i != 0 {
			rr.prepareRecheck(t)
		}
		row := rr.run(t, "stopped", ports.ErrStopped)
		run, err := rr.store.Run(rr.ctx, rr.prep.RunID)
		must(t, err)
		receipts, err := rr.store.CurrentChecks(rr.ctx, taskOne, &rr.prep.RunID)
		must(t, err)
		if len(receipts) != 0 || row.Product != nil || run.Outcome == nil || *run.Outcome != "stopped" {
			t.Fatalf("invalid STOP settlement: %+v,%v,%+v", row.Product, receipts, run)
		}
	}
	if rr.workerCalls != 1 {
		t.Fatal("recheck launched worker")
	}
}

type stopAtSettlement struct {
	ports.LocalRunTx
	before func(ports.RunOutcome)
}

func (s stopAtSettlement) SettleRun(ctx context.Context, out ports.RunOutcome) (ports.RunRecord, error) {
	s.before(out)
	return s.LocalRunTx.SettleRun(ctx, out)
}

func TestReviewStopBeatsFailedRecheckSettlement(t *testing.T) {
	rr := newReviewRegression(t, nil, nil)
	rr.onCheck = func(ports.ExecRequest) int { return 7 }
	rr.run(t, "blocked", "CHECKS_FAILED")
	before, err := rr.store.NoticeHistory(rr.ctx, taskOne)
	must(t, err)
	rr.prepareRecheck(t)
	rr.engine.Runs = stopAtSettlement{rr.store, func(out ports.RunOutcome) {
		if out.Reason == nil || *out.Reason != "CHECKS_FAILED" {
			t.Fatalf("unexpected attempted settlement: %+v", out)
		}
		_, err := rr.store.RequestStop(rr.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &rr.prep.RunID})
		must(t, err)
	}}
	rr.run(t, "stopped", ports.ErrStopped)
	run, err := rr.store.Run(rr.ctx, rr.prep.RunID)
	must(t, err)
	after, err := rr.store.NoticeHistory(rr.ctx, taskOne)
	must(t, err)
	if run.Outcome == nil || *run.Outcome != "stopped" || len(after) != len(before) {
		t.Fatalf("failed settlement overtook STOP: %+v %v", run, after)
	}
}
