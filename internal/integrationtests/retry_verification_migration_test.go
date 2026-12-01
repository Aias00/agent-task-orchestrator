package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestRetryChecksOnlyRequiresExactApproval(t *testing.T) {
	cfg := map[string]any{"agent": map[string]any{"kind": "codex"}}
	r := newReviewRegression(t, cfg, nil)
	reviews := 0
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult { reviews++; return regressionVerdict("approve") }
	passing := false
	r.onCheck = func(ports.ExecRequest) int {
		if passing {
			return 0
		}
		return 7
	}
	prior := r.run(t, "blocked", "CHECKS_FAILED")
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	passing = true
	r.run(t, "blocked", "REVIEW_REQUIRED")
	if reviews != 0 {
		t.Fatal("checks-only ran the reviewer")
	}
	r.prep.ChecksOnly = false
	r.prepareRecheck(t)
	approved := r.run(t, "completed", "")
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	passing = false
	failed := r.run(t, "blocked", "CHECKS_FAILED")
	if !bytes.Equal(failed.Product.Document, approved.Product.Document) {
		t.Fatal("failed recheck replaced the approved product")
	}
	r.prepareRecheck(t)
	passing = true
	r.run(t, "completed", "")
	path := filepath.Join(prior.Worktree.Path, "changed.txt")
	must(t, os.WriteFile(path, []byte("new content"), 0600))
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	must(t, os.Remove(path))
	_, err := r.app.SetReviewer(r.ctx, auth.LocalCaller(), ports.ReviewerRequest{TaskID: taskOne, Agent: ports.AgentSelection{
		Kind: ports.ProviderCodex, Model: pointer("new-model"),
	}})
	must(t, err)
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	if reviews != 1 || r.workerCalls != 2 {
		t.Fatalf("checks-only dispatched an adapter: worker=%d review=%d", r.workerCalls, reviews)
	}
}

func TestRetryChecksCannotApproveTransientDrift(t *testing.T) {
	for _, kind := range []string{"checks-failed", "writes", "restores"} {
		t.Run(kind, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, func(c map[string]any) {
				argv := [][]string{{"fixture", "one"}}
				if kind == "restores" {
					argv = append(argv, []string{"fixture", "two"})
				}
				c["max_attempts"] = 1
				c["acceptance"] = []map[string]any{{"id": "fixture", "kind": "command", "description": "check", "checks": argv}}
			})
			path := filepath.Join(r.prep.Worktree.Path, "app.py")
			r.onCheck = func(req ports.ExecRequest) int {
				if kind == "checks-failed" {
					return 7
				}
				if req.Argv[1] == "one" {
					must(t, os.WriteFile(path, []byte("mutated by command"), 0600))
				} else {
					must(t, os.WriteFile(path, []byte("# turn 1"), 0600))
				}
				return 0
			}
			reason := ports.ErrProductChanged
			if kind == "checks-failed" {
				reason = "CHECKS_FAILED"
			}
			r.run(t, "blocked", reason)
			must(t, os.WriteFile(path, []byte("# turn 1"), 0600))
			checks, evidence, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, false)
			must(t, err)
			if len(checks) != 1 || len(evidence) != 1 {
				t.Fatalf("receipt missing: %+v / %+v", checks, evidence)
			}
			if kind == "checks-failed" {
				if evidence[0].State != "failed" || checks[0].Diagnostic == nil || checks[0].Diagnostic.ExitCode != 7 {
					t.Fatalf("actual failing check has no current evidence: %+v / %+v", checks, evidence)
				}
			} else if checks[0].State != "passed" || evidence[0].State != "pending" || evidence[0].Reason == nil || *evidence[0].Reason != "check_changed_snapshot" {
				t.Fatalf("mutating check endorsed the snapshot: %+v / %+v", checks, evidence)
			}
		})
	}
}

func TestRetryChecksWritingProtectedPathStopBothRuns(t *testing.T) {
	r := newReviewRegression(t, nil, map[string]any{"protected_paths": []string{"protected.txt"}})
	path := filepath.Join(r.prep.Worktree.Path, "protected.txt")
	calls := 0
	r.onCheck = func(ports.ExecRequest) int {
		calls++
		must(t, os.WriteFile(path, []byte("check edit"), 0600))
		return 0
	}
	r.run(t, "blocked", ports.ErrGuardrailViolation)
	must(t, os.Remove(path))
	r.prepareRecheck(t)
	r.run(t, "blocked", ports.ErrGuardrailViolation)
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	violations := 0
	for _, e := range events {
		if e.Kind == "guardrail_violation" {
			violations++
		}
	}
	if calls != 2 || r.workerCalls != 1 || violations != 2 {
		t.Fatalf("calls=%d worker=%d violations=%d", calls, r.workerCalls, violations)
	}
}

func TestRetryRecheckExceptionSettlesOwnedRun(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	r.run(t, "completed", "")
	for _, tc := range []struct {
		failure error
		reason  ports.ErrorCode
	}{
		{contract.Error(ports.ErrProductChanged, nil), ports.ErrProductChanged},
		{errors.New("synthetic worktree read failure"), ports.ErrInternal},
		{&os.PathError{Op: "read", Path: "synthetic", Err: os.ErrPermission}, ports.ErrInternal},
	} {
		r.prepareRecheck(t)
		r.engine.Worktrees = retryBrokenWorktree{Worktrees: r.engine.Worktrees, err: tc.failure}
		r.run(t, "blocked", tc.reason)
		run, err := r.store.Run(r.ctx, r.prep.RunID)
		must(t, err)
		if run.State != ports.RunSettled || run.Outcome == nil || *run.Outcome != "blocked" ||
			run.Reason == nil || *run.Reason != tc.reason {
			t.Fatalf("recheck did not settle: %+v", run)
		}
	}
	if r.workerCalls != 1 {
		t.Fatal("recheck dispatched a worker")
	}
}

type retryBrokenWorktree struct {
	ports.Worktrees
	err error
}

func (w retryBrokenWorktree) Verify(_ context.Context, wt ports.Worktree) (ports.Worktree, error) {
	return wt, w.err
}

func TestRetryFrozenCheckRoundsAndRecovery(t *testing.T) {
	r := newReviewRegression(t, nil, nil, func(c map[string]any) {
		c["acceptance"] = []map[string]any{
			{"id": "artifact", "kind": "command", "description": "two ordered commands", "checks": [][]string{{"first", " 参数 "}, {"artifact"}}},
			{"id": "gate", "kind": "command", "description": "host gate", "checks": [][]string{{"gate"}}},
		}
	})
	gate := false
	var calls [][]string
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		path := filepath.Join(req.Worktree, "artifact")
		if r.workerCalls == 1 {
			must(t, os.WriteFile(path, nil, 0600))
		} else {
			must(t, os.Remove(path))
			must(t, os.WriteFile(filepath.Join(req.Worktree, "product.txt"), []byte("worker product"), 0600))
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.onCheck = func(req ports.ExecRequest) int {
		calls = append(calls, req.Argv)
		switch req.Argv[0] {
		case "artifact":
			_, err := os.Stat(filepath.Join(req.Directory, "artifact"))
			if errors.Is(err, os.ErrNotExist) {
				return 1
			}
			must(t, err)
		case "gate":
			if !gate {
				return 7
			}
		}
		return 0
	}
	initial := r.run(t, "blocked", "CHECKS_FAILED")
	initialDoc := append([]byte(nil), initial.Product.Document...)
	r.prepareRecheck(t)
	failed := r.run(t, "blocked", "CHECKS_FAILED")
	failedRun := r.prep.RunID
	if !bytes.Equal(initialDoc, failed.Product.Document) {
		t.Fatal("failed recheck changed the prior product")
	}
	gate = true
	must(t, os.WriteFile(filepath.Join(initial.Worktree.Path, "artifact"), nil, 0600))
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	passed := r.run(t, "completed", "")
	history, _, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, true)
	must(t, err)
	wantStates := []string{"passed", "failed", "failed", "failed", "failed", "failed", "passed", "passed"}
	wantRuns := []ports.RunID{runOne, runOne, runOne, runOne, failedRun, failedRun, r.prep.RunID, r.prep.RunID}
	wantAttempts := []ports.Attempt{1, 1, 2, 2, 1, 1, 1, 1}
	if len(history) != len(wantStates) || len(calls) != 12 || r.workerCalls != 2 || passed.Spec.Digest != initial.Spec.Digest || passed.Product.Branch != initial.Product.Branch {
		t.Fatalf("history=%v calls=%v workers=%d", history, calls, r.workerCalls)
	}
	for i, check := range history {
		if check.State != wantStates[i] || *check.Proof.Binding.RunID != wantRuns[i] || *check.Proof.Binding.Attempt != wantAttempts[i] {
			t.Fatalf("bound check %d: %+v", i, check)
		}
	}
	if history[2].Diagnostic == nil || history[2].Diagnostic.CommandIndex != 2 || history[2].Diagnostic.ExitCode != 1 ||
		history[3].Diagnostic == nil || history[3].Diagnostic.ExitCode != 7 || history[0].Proof.ReceiptID == history[2].Proof.ReceiptID {
		t.Fatalf("diagnostics or receipts lost: %+v", history)
	}
	for i := 0; i < len(calls); i += 3 {
		want := [][]string{{"first", " 参数 "}, {"artifact"}, {"gate"}}
		if !reflect.DeepEqual(calls[i:i+3], want) {
			t.Fatalf("frozen argv changed: %q", calls)
		}
	}
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	var finished []bool
	for _, e := range events {
		if e.Kind == "checks_finished" {
			entry := decode[struct{ Passed bool }](t, e.Detail)
			finished = append(finished, entry.Passed)
		}
	}
	if !reflect.DeepEqual(finished, []bool{false, false, false, true}) {
		t.Fatalf("unexpected check settlement trace: %v", finished)
	}
}

func TestRetryVerificationGuardsPrecedeChecksAndCompletion(t *testing.T) {
	r := newReviewRegression(t, nil, map[string]any{"protected_paths": []string{"README.md"}})
	var order []string
	r.engine.Products = retryCheckOrder{Products: r.engine.Products, diff: func() { order = append(order, "diff") }}
	r.onCheck = func(ports.ExecRequest) int { order = append(order, "check"); return 0 }
	r.engine.Verify = retryCheckReceiptObserver{VerificationTx: r.store, saved: func(ctx context.Context, set ports.CheckSet) error {
		order = append(order, "receipts")
		row, err := r.store.Task(ctx, taskOne)
		if err != nil {
			return err
		}
		if row.Product != nil && row.Product.Run.RunID == set.Run.RunID {
			t.Fatal("run published its product before saving check receipts")
		}
		must(t, r.store.SaveChecks(ctx, set))
		conflict := set
		conflict.Receipts = append([]ports.CheckReceipt(nil), set.Receipts...)
		conflict.Receipts[0].Excerpt = "different synthetic delivery for the same attempt"
		requireCode(t, r.store.SaveChecks(ctx, conflict), ports.ErrRequestConflict)
		return nil
	}}
	for i := range 2 {
		if i != 0 {
			r.prep.ChecksOnly = true
			r.prepareRecheck(t)
		}
		order = nil
		row := r.run(t, "completed", "")
		events, err := r.store.Events(r.ctx, taskOne, nil, 200)
		must(t, err)
		var kinds []string
		for _, e := range events {
			if e.Ref.RunID != nil && *e.Ref.RunID == r.prep.RunID {
				switch e.Kind {
				case "verification_dispatch_open", "checks_finished":
					kinds = append(kinds, e.Kind)
				}
			}
		}
		if len(order) < 4 || !reflect.DeepEqual(order[:4], []string{"diff", "check", "diff", "receipts"}) ||
			!reflect.DeepEqual(kinds, []string{"verification_dispatch_open", "checks_finished"}) {
			t.Fatalf("verification order calls=%v trace=%v", order, kinds)
		}
		checks, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
		must(t, err)
		if len(checks) != 1 {
			t.Fatalf("checks=%+v", checks)
		}
		digest, err := contract.ProductChecksDigest([]string{checks[0].Proof.ReceiptID})
		must(t, err)
		if digest != row.Product.ChecksSHA256 || row.Product.Run.RunID != r.prep.RunID {
			t.Fatalf("product leaked across run or receipts: %+v", row.Product)
		}
	}
	if r.workerCalls != 1 {
		t.Fatal("recheck ran worker")
	}
}

type retryCheckOrder struct {
	ports.Products
	diff func()
}

func (p retryCheckOrder) Diff(ctx context.Context, wt ports.Worktree, patch bool) (ports.DiffView, error) {
	p.diff()
	return p.Products.Diff(ctx, wt, patch)
}

type retryCheckReceiptObserver struct {
	ports.VerificationTx
	saved func(context.Context, ports.CheckSet) error
}

func (tx retryCheckReceiptObserver) SaveChecks(ctx context.Context, set ports.CheckSet) error {
	if err := tx.VerificationTx.SaveChecks(ctx, set); err != nil {
		return err
	}
	return tx.saved(ctx, set)
}

func TestRetryLegacyWorkerTimeoutStreakSurvivesVerification(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil)
	normalWorker := r.onWorker
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked}
	}
	r.run(t, "blocked", "WORKER_BLOCKED")
	retryPrepareKind(t, r, ports.RunResume)
	active := r.prep.RunID
	second := r.run(t, "blocked", "WORKER_BLOCKED")
	retrySQL(t, r, `UPDATE runs SET worker_timed_out=1, timeout_seconds=600, timeout_source='default', error_code='TIMEOUT' WHERE id=?`, runOne)
	retrySQL(t, r, `UPDATE runs SET worker_timed_out=1, timeout_seconds=600, timeout_source='resume_override', error_code='TIMEOUT' WHERE id=?`, active)
	before, _, err := r.store.StatusHistory(r.ctx, second)
	must(t, err)
	r.prepareRecheck(t)
	r.onCheck = func(ports.ExecRequest) int { return 7 }
	failed := r.run(t, "blocked", "CHECKS_FAILED")
	saved, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "synthetic", true)
	must(t, err)
	defer saved.Close()
	history, streak, err := saved.StatusHistory(r.ctx, failed)
	must(t, err)
	if len(history) != 3 || !reflect.DeepEqual(history[:2], before) || history[2]["worker_timed_out"] != false ||
		streak["count"] != 2 || streak["first_run_id"] != runOne || streak["last_run_id"] != active ||
		streak["timeout_seconds"] != int64(600) || !reflect.DeepEqual(streak["timeout_sources"], []any{"default", "resume_override"}) {
		t.Fatalf("recheck replaced historical timeout provenance: %+v / %+v", history, streak)
	}
	retryPrepareKind(t, r, ports.RunResume)
	r.onWorker = normalWorker
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult { return ports.ReviewResult{Code: "PROCESS_ERROR"} }
	r.onCheck = func(ports.ExecRequest) int { return 0 }
	resumed := r.run(t, "blocked", "PROCESS_ERROR")
	history, streak, err = r.store.StatusHistory(r.ctx, resumed)
	must(t, err)
	last := history[len(history)-1]
	if streak != nil || !reflect.DeepEqual(history[:2], before) || last["worker_timed_out"] != false || last["timeout_source"] != nil ||
		!strings.Contains(string(retryStageOfRaw(t, r)), `"execution_deadline":null`) || resumed.Spec.Digest != second.Spec.Digest {
		t.Fatalf("unlimited resume did not preserve or break the appropriate streak: %+v / %+v", history, streak)
	}
}

func retryStageOfRaw(t *testing.T, r *reviewRegression) ports.JSONDocument {
	t.Helper()
	run, err := r.store.Run(r.ctx, r.prep.RunID)
	must(t, err)
	return run.Stage
}

func TestRetryReviewerMutationRemainsARecoveryFence(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1}, nil)
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		return regressionVerdict("request_changes", regressionFinding("F1"))
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	r.prep.ChecksOnly = false
	r.prepareRecheck(t)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		must(t, os.WriteFile(filepath.Join(req.Worktree, "unexpected.txt"), nil, 0600))
		return regressionVerdict("approve")
	}
	row := r.run(t, "blocked", "MUTATION_VIOLATION")
	id, err := contract.NewID("run")
	must(t, err)
	prep := r.prep
	prep.RunID, prep.ChecksOnly, prep.ExpectedRowRevision = ports.RunID(id), true, row.Revision
	_, err = r.store.PrepareRun(r.ctx, prep)
	requireCode(t, err, ports.ErrExecutionUnknown)
	page, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if len(page.Items) != 1 || r.workerCalls != 1 {
		t.Fatalf("mutating reviewer created an approval or caused a worker repeat: %+v", page)
	}
}

func TestRetryLegacyAdvisoryRowsUpgradeWithoutGrantingCompletion(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, retryManualCriterion)
	initial := r.run(t, "completed", "")
	r.app.Products, r.app.Worktrees, r.app.Locks = r.engine.Products, r.engine.Worktrees, r.engine.Locks
	req := ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}}
	accepted, err := r.app.Accept(r.ctx, auth.LocalCaller(), req)
	must(t, err)
	delivery, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	history, _, err := r.store.StatusHistory(r.ctx, initial)
	must(t, err)
	_, err = r.store.CommitDrain(r.ctx, "fixture", ports.Drain)
	must(t, err)
	retrySQL(t, r, "UPDATE tasks SET reason='CHECKS_FAILED' WHERE id=?", taskOne)
	retrySQL(t, r, "UPDATE checks SET state='failed',receipt_id='old-receipt',output_excerpt='private legacy output' WHERE task_id=?", taskOne)
	db, err := sql.Open("sqlite", r.path)
	must(t, err)
	defer db.Close()
	_, err = db.ExecContext(r.ctx, `DROP INDEX idx_checks_attempt;
		ALTER TABLE checks DROP COLUMN attempt;
		ALTER TABLE checks DROP COLUMN diagnostic_json;
		ALTER TABLE reviews DROP COLUMN product_id;
		ALTER TABLE reviews DROP COLUMN reviewer_sha256;
		ALTER TABLE runs DROP COLUMN worker_timed_out;
		UPDATE events SET detail_json='{"attempt":1,"passed":false}' WHERE kind='checks_finished';
		PRAGMA user_version=2;`)
	must(t, err)
	_, err = sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "synthetic", true)
	requireCode(t, err, ports.ErrLocalSchemaMismatch)
	for range 2 {
		v, err := sqlite.MigrateLocal(r.ctx, r.path, ports.NotificationUpgrade)
		must(t, err)
		if v != ports.LocalSchemaVersion {
			t.Fatalf("schema=%d", v)
		}
		row, err := r.store.Task(r.ctx, taskOne)
		must(t, err)
		checks, criteria, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, true)
		must(t, err)
		current, _, err := r.store.StatusHistory(r.ctx, row)
		must(t, err)
		notices, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if row.Summary.State != "completed" || !row.LegacyAdvisoryCompletion || row.Acceptance == nil ||
			!bytes.Equal(row.Acceptance.Detail, accepted.Detail) || row.Product.ID != initial.Product.ID ||
			!reflect.DeepEqual(current, history) || !reflect.DeepEqual(notices, delivery) {
			t.Fatalf("upgrade rewrote historical completion: %+v", row)
		}
		if len(checks) != 1 || checks[0].Proof.ReceiptID != "old-receipt" || checks[0].Proof.Binding.Attempt != nil || checks[0].Diagnostic != nil ||
			checks[0].Excerpt != "private legacy output" || criteria[1].State != "pending" {
			t.Fatalf("legacy check became fresh evidence: %+v / %+v", checks, criteria)
		}
		var integrity string
		must(t, db.QueryRowContext(r.ctx, "PRAGMA integrity_check").Scan(&integrity))
		if integrity != "ok" {
			t.Fatalf("integrity=%s", integrity)
		}
	}
	_, err = r.store.CommitDrain(r.ctx, "fixture", ports.Open)
	must(t, err)
	view, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}, CheckHistory: true})
	must(t, err)
	public := presentation.New().Status(view)
	if public["status"] != "blocked" || public["reason"] != "CHECKS_FAILED" {
		t.Fatalf("legacy advisory completion publicly usable: %+v", public)
	}
	wire, err := contract.Encode(public)
	must(t, err)
	report := make(map[string]map[string]any)
	publicDoc := decode[map[string]json.RawMessage](t, wire)
	for _, key := range []string{"legacy_acceptance", "acceptance"} {
		report[key] = decode[map[string]any](t, publicDoc[key])
	}
	acceptedDoc := decode[map[string]any](t, accepted.Detail)
	if acceptedDoc["decision"] == nil {
		t.Fatal("fixture did not record an actor-bound decision")
	}
	delete(acceptedDoc, "decision") // The read-scoped historical projection excludes actor details.
	if !reflect.DeepEqual(report["legacy_acceptance"], acceptedDoc) || report["acceptance"]["disposition"] != "not_recorded" {
		t.Fatalf("old human decision appeared current: %v", report)
	}
	if bytes.Contains(wire, []byte("private legacy output")) {
		t.Fatal("public projection exposed private check output")
	}
	_, err = r.app.Accept(r.ctx, auth.LocalCaller(), req)
	requireCode(t, err, ports.ErrChecksRequired)
	_, err = r.app.Cleanup(r.ctx, auth.LocalCaller(), ports.CleanupRequest{TaskID: taskOne, Confirm: true})
	requireCode(t, err, ports.ErrCleanupBlocked)
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	r.prep.ChecksOnly = false
	r.prepareRecheck(t)
	fresh := r.run(t, "completed", "")
	checks, _, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, true)
	must(t, err)
	if fresh.LegacyAdvisoryCompletion || len(checks) != 3 || checks[0].Proof.Binding.Attempt != nil || checks[0].Proof.ReceiptID != "old-receipt" {
		t.Fatalf("recheck lost or reused historical evidence: %+v / %+v", fresh, checks)
	}
}

func TestRetryFailingRunsEmitOneCodexNoticeEach(t *testing.T) {
	r := newReviewRegression(t, nil, nil, func(c map[string]any) { c["max_attempts"] = 1 })
	const session = "11111111-2222-4333-8444-555555555555"
	retrySQL(t, r, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	r.onCheck = func(ports.ExecRequest) int { return 7 }
	r.run(t, "blocked", "CHECKS_FAILED")
	r.prepareRecheck(t)
	rechecked := r.prep.RunID
	r.run(t, "blocked", "CHECKS_FAILED")
	retryPrepareKind(t, r, ports.RunResume)
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked}
	}
	r.run(t, "blocked", "WORKER_BLOCKED")
	notices, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(notices) != 3 {
		t.Fatalf("notices=%+v", notices)
	}
	for i, id := range []ports.RunID{runOne, rechecked, r.prep.RunID} {
		n := notices[i]
		if n.Kind != ports.NoticeFailure || n.Target == nil || *n.Target != session || n.State != ports.NoticePending ||
			n.DedupeKey != "failure:"+string(taskOne)+":"+string(id) {
			t.Fatalf("wrong notice for %s: %+v", id, n)
		}
	}
}
