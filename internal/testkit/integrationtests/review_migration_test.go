package integrationtests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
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
	engine      *runtime.Executor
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
	git := initGitFixture(t, f)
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
	adapter := fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
		return fixtureCoverage(t, req, spec.Contract.Acceptance, rr.onReview(req))
	})
	checks := verification.Checks{Tasks: f.store, Tx: f.store, Products: repository, Env: []string{}, Exec: fixtureExec(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		code := rr.onCheck(req)
		result := ports.ProcessResult{ExitCode: &code, Cleanup: ports.ProcessExited, Code: platform.OK}
		if code != 0 {
			result.Code = "PROCESS_ERROR"
		}
		return result, nil
	})}
	rr.engine = &runtime.Executor{
		Rows: f.store, Runs: f.store, Material: f.store, Control: f.store,
		Verify: f.store, Proof: f.store, Worktrees: repository, Products: repository, Publication: f.store, Checks: checks,
		Packages:  verification.Packages{Git: repository, Exec: platform.Executor{}, Env: []string{}},
		Inspector: f.process, Locks: platform.Locks{}, Codec: codec,
		Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
			rr.workerCalls++
			result := rr.onWorker(req)
			// Emulate a complete report unless a test supplies explicit evidence.
			if result.RepairChecks == nil && result.Status == ports.WorkerCompleted {
				for _, item := range req.RepairItems {
					result.RepairChecks = append(result.RepairChecks, ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "app.py", Lines: "L1", Observation: "fixture checked " + item.ID})
				}
			}
			return result
		})},
		Reviewers: map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: adapter, ports.ProviderClaude: adapter, ports.ProviderAGY: adapter},
		StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"), Redact: func(s string) string { return s },
	}
	return rr
}

// Fixture adapters emulate a reviewer returning the required receipt. Explicit
// checked_items (including a non-nil empty slice) always pass through unchanged.
func fixtureCoverage(t *testing.T, req ports.ReviewRequest, criteria []ports.Criterion, result ports.ReviewResult) ports.ReviewResult {
	t.Helper()
	v := result.Verdict
	if !result.OK || v == nil || v.CheckedItems != nil {
		return result
	}
	const cases = "\nrule fixture behavior\noriginal empty | fixture result\nvariant absent | fixture comparison"
	_, after, repair := strings.Cut(req.Prompt, "Previous blocker findings to re-verify\n")
	if !repair {
		for _, c := range criteria {
			v.CheckedItems = append(v.CheckedItems, "criterion "+c.ID+cases)
		}
		return result
	}
	line, _, _ := strings.Cut(after, "\n")
	old := decode[[]ports.Finding](t, []byte(line))
	for _, prev := range old {
		state := "resolved"
		for _, f := range v.Findings {
			if f.ID == prev.ID && f.Severity == "blocker" {
				state = "unresolved"
			}
		}
		v.CheckedItems = append(v.CheckedItems, "recheck "+prev.ID+" "+state+cases)
	}
	return result
}

func regressionVerdict(decision string, findings ...ports.Finding) ports.ReviewResult {
	return ports.ReviewResult{OK: true, Code: "OK", Verdict: &ports.ReviewVerdict{Verdict: decision, Summary: decision, Findings: findings,
		Assessments: &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: "pass", Summary: "Checked requirements"}, CodeQuality: ports.Assessment{Conclusion: "pass", Summary: "Checked quality"}}}}
}

const fixtureCases = "\noriginal empty\nvariant absent"

func regressionFinding(id string) ports.Finding {
	return ports.Finding{ID: id, File: "app.py", Lines: "L1", Severity: "blocker", Category: "correctness", Title: "Fix condition", Evidence: "Wrong branch", RequiredFix: "item Handle missing input" + fixtureCases}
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
		if !strings.Contains(req.Prompt, "Wrong branch") || !strings.Contains(req.Prompt, "Paths changed since the previous review") {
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

func TestReportedCoverageSurvivesRepairAndPaging(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil, func(w map[string]any) {
		w["acceptance"] = []map[string]any{
			{"id": "access", "kind": "command", "description": "Withdraw controls on denial", "checks": [][]string{{"access-check"}}},
			{"id": "history", "kind": "command", "description": "Show only the latest round as current", "checks": [][]string{{"history-check"}}},
		}
	})
	const denied = "criterion access\nrule Withdraw controls on denial\noriginal case pass | 401 | details | replay hid details" +
		"\nvariant case fail | 401 | open form | replay retained draft || case fail | 404 revocation | open form | replay retained draft" +
		" || case fail | 404 revocation | submit | replay left button enabled || case unverified | late response | cache | trace missing"
	const historyCheck = "criterion history\nrule Only the latest round is current\noriginal case fail | same run | old round | replay showed current" +
		"\nvariant case fail | new run | old round | replay showed current"
	access, stale := regressionFinding("denied"), regressionFinding("stale")
	access.RequiredFix = "item Clear the draft on 401\nitem Clear the draft on 404 revocation\nitem Disable submit on 404 revocation\noriginal 401 draft\nvariant 404 draft"
	stale.RequiredFix = "item Retire old rounds in the same run\nitem Retire old rounds across runs\noriginal same run\nvariant new run"
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 2 && (len(req.RepairItems) != 9 || !strings.Contains(req.Prompt, "denied:3") || !strings.Contains(req.Prompt, "stale:2") ||
			!strings.Contains(req.Prompt, "404 revocation") || !strings.Contains(req.Prompt, "across runs") || !strings.Contains(req.Prompt, "trace missing")) {
			t.Fatal("worker lost a comparison, obligation or evidence gap")
		}
		return worker(req)
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		if req.Binding.Round == 1 {
			if !strings.Contains(req.Prompt, "criterion <criterion_id>") || !strings.Contains(req.Prompt, "meaningful combinations") ||
				!strings.Contains(req.Prompt, "each blocking combination") || !strings.Contains(req.Prompt, "case <pass|fail|unverified|not_applicable>") {
				t.Fatal("initial review omitted criterion coverage")
			}
			result := regressionVerdict("request_changes", access, stale)
			result.Verdict.CheckedItems = []string{denied, historyCheck}
			result.Verdict.Assessments.MissingEvidence = []string{"access: trace missing"}
			return result
		}
		if !strings.Contains(req.Prompt, "recheck <previous_finding_id> <disposition>") || !strings.Contains(req.Prompt, "fixture checked denied:3") ||
			!strings.Contains(req.Prompt, "fixture checked stale:2") || strings.Contains(req.Prompt, "meaningful combinations") {
			t.Fatal("missing per-blocker verification")
		}
		result := regressionVerdict("request_changes", access)
		result.Verdict.CheckedItems = []string{
			"recheck denied variant\nrule Clear all task controls\noriginal 401 draft | cleared\nvariant 404 draft | draft visible (denied:2), submit disabled (denied:3)",
			"recheck stale resolved\nrule Only the latest round is current\noriginal same run | Old round became historical\nvariant new run | New run also superseded the old round",
		}
		return result
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if len(history.Items) != 2 || r.workerCalls != 2 {
		t.Fatal("coverage changed the rework budget")
	}
	type reviewRow struct {
		ID int64 `json:"review_id"`
	}
	first := decode[reviewRow](t, history.Items[0]).ID
	reply := panelsCLI(t, r, "project", "reviews", string(taskOne), "--review-id", fmt.Sprint(first), "--section", "checked_items", "--limit", "1")
	requireReply(t, reply, "")
	page := decode[struct {
		Items  []string
		Checks []struct {
			Cases []map[string]string `json:"cases"`
		} `json:"reported_coverage"`
	}](t, reply.Data)
	if len(page.Items) != 1 || page.Items[0] != denied || len(page.Checks) != 1 || len(page.Checks[0].Cases) != 5 ||
		page.Checks[0].Cases[2]["condition"] != "404 revocation" || page.Checks[0].Cases[3]["path"] != "submit" || page.Checks[0].Cases[4]["outcome"] != "unverified" {
		t.Fatalf("missing first-pass evidence: %s", reply.Data)
	}
	id := decode[reviewRow](t, history.Items[1]).ID
	for cursor, want := range []struct{ id, state string }{{"denied", "variant"}, {"stale", "resolved"}} {
		reply := panelsCLI(t, r, "project", "reviews", string(taskOne), "--review-id", fmt.Sprint(id),
			"--section", "checked_items", "--limit", "1", "--cursor", fmt.Sprint(cursor))
		requireReply(t, reply, "")
		page := decode[struct {
			Items  []string
			Checks []map[string]string `json:"reported_coverage"`
		}](t, reply.Data)
		if len(page.Items) != 1 || len(page.Checks) != 1 || page.Checks[0]["previous_finding_id"] != want.id ||
			page.Checks[0]["disposition"] != want.state || !strings.HasSuffix(page.Items[0], "variant "+page.Checks[0]["variant"]) {
			t.Fatalf("coverage did not follow its raw item: %s", reply.Data)
		}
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
