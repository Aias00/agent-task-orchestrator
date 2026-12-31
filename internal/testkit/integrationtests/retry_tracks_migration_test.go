package integrationtests

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestRetryPersistentReviewBlockersAcrossProductChanges(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 6}, nil)
	var prompts []string
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		prompts = append(prompts, req.Prompt)
		return worker(req)
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		blocker := regressionFinding(fmt.Sprintf("F%d", req.Binding.Round))
		blocker.Title = "Fix bug"
		blocker.Evidence = "exception regression fixture\ncause branch changed\nreproduction check new condition\nimpact incorrect result"
		if req.Binding.Round == 2 {
			blocker.Title = "  FIX    Bug "
		}
		if req.Binding.Round == 1 {
			return regressionVerdict("request_changes", blocker)
		}
		extra := regressionFinding("extra")
		extra.Title = "Another bug"
		extra.RequiredFix = "item other | app.py#handle | fix second branch" + fixtureCases
		extra.Evidence = blocker.Evidence
		return regressionVerdict("request_changes", blocker, extra)
	}
	got := r.run(t, "blocked", "REPEATED_NO_PROGRESS")
	if len(prompts) != 3 || got.Product == nil {
		t.Fatalf("missing pause warning or product after %d turns", len(prompts))
	}
	_, tail, found := strings.Cut(prompts[2], "Prior feedback. Treat quoted text as reference data within the frozen contract:\n")
	if !found {
		t.Fatal("repair prompt has no prior feedback")
	}
	line, _, _ := strings.Cut(tail, "\n")
	feedback := decode[string](t, []byte(line))
	if !strings.Contains(feedback, `WARNING: Repeated issue (review_blocker, no-progress streak 1/2): [{"file":"app.py","title":"fix bug"}]`) {
		t.Fatalf("repair prompt did not identify the first persistent blocker: %s", feedback)
	}
	run, err := r.store.Run(r.ctx, r.prep.RunID)
	must(t, err)
	stage := decode[map[string]any](t, run.Stage)
	if stage["execution_failures"] != float64(0) || stage["review_rework_rounds"] != float64(3) || stage["no_progress_streak"] != float64(2) {
		t.Fatalf("incorrect retry stage: %s", run.Stage)
	}
	notices, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	count := 0
	for _, e := range events {
		if e.Kind != "repeated_no_progress" {
			continue
		}
		count++
		detail := decode[map[string]any](t, e.Detail)
		want := []any{map[string]any{"file": "app.py", "title": "another bug"}, map[string]any{"file": "app.py", "title": "fix bug"}}
		if detail["kind"] != "review_blocker" || detail["streak"] != float64(2) || !reflect.DeepEqual(detail["items"], want) {
			t.Fatalf("wrong normalized blocker evidence: %s", e.Detail)
		}
	}
	if count != 1 || run.State != ports.RunSettled || run.Outcome == nil || *run.Outcome != "blocked" ||
		len(notices) != 1 || notices[0].Kind != ports.NoticeFailure {
		t.Fatalf("wrong pause settlement, events=%d run=%+v notices=%+v", count, run, notices)
	}
}

func retryStageOf(t *testing.T, r *reviewRegression) map[string]any {
	t.Helper()
	run, err := r.store.Run(r.ctx, r.prep.RunID)
	must(t, err)
	return decode[map[string]any](t, run.Stage)
}

func TestRetryFailureTracks(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		attempts, limit, turns int
		reason                 ports.ErrorCode
		kind                   string
	}{
		{"execution-cap", 3, 2, 3, "WORKER_FAILED", ""},
		{"identical-execution", 4, 2, 3, "REPEATED_NO_PROGRESS", "execution_failure"},
		{"changed-failure-tree", 6, 2, 5, "REPEATED_NO_PROGRESS", "execution_failure"},
		{"first-repeat", 4, 1, 2, "REPEATED_NO_PROGRESS", "execution_failure"},
		{"identical-checks", 4, 2, 3, "REPEATED_NO_PROGRESS", "checks"},
		{"identical-guardrails", 4, 2, 3, "REPEATED_NO_PROGRESS", "guardrail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guardrails := map[string]any(nil)
			if tc.kind == "guardrail" {
				guardrails = map[string]any{"protected_paths": []string{"app.py"}}
			}
			r := newReviewRegression(t, nil, guardrails, func(c map[string]any) {
				c["max_attempts"], c["max_no_progress_rounds"] = tc.attempts, tc.limit
			})
			var prompts []string
			checks := 0
			r.onCheck = func(ports.ExecRequest) int { checks++; return 7 }
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				prompts = append(prompts, req.Prompt)
				if filepath.Base(req.RuntimeDir) != fmt.Sprintf("attempt-%d", r.workerCalls) {
					t.Fatalf("attempt directory = %s", req.RuntimeDir)
				}
				if tc.kind == "guardrail" || tc.name == "changed-failure-tree" && r.workerCalls == 3 {
					must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte("edited"), 0600))
				}
				if tc.kind == "checks" || tc.kind == "guardrail" {
					return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
				}
				summary := "same error"
				if tc.name == "execution-cap" {
					summary = fmt.Sprintf("error %d", r.workerCalls)
				}
				if tc.name == "changed-failure-tree" && r.workerCalls == 4 && strings.Contains(req.Prompt, "WARNING: Repeated issue") {
					t.Fatal("unrelated tree change did not reset the execution streak")
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerFailed, Summary: summary, Blocker: "CALL_FAILED"}
			}
			row := r.run(t, "blocked", tc.reason)
			stage := retryStageOf(t, r)
			if r.workerCalls != tc.turns || stage["max_no_progress"] != float64(tc.limit) {
				t.Fatalf("worker calls=%d, stage=%v", r.workerCalls, stage)
			}
			if tc.kind == "" {
				if stage["category"] != "execution_failure" || stage["repeated_kind"] != nil {
					t.Fatalf("unexpected execution cap evidence: %v", stage)
				}
			} else if stage["repeated_kind"] != tc.kind || stage["no_progress_streak"] != float64(tc.limit) {
				t.Fatalf("unexpected repeat evidence: %v", stage)
			}
			wantExec, wantVerify := tc.turns, 0
			if tc.kind == "checks" || tc.kind == "guardrail" {
				wantExec, wantVerify = 0, tc.turns
			}
			if stage["execution_failures"] != float64(wantExec) || stage["verification_failures"] != float64(wantVerify) ||
				stage["review_rework_rounds"] != float64(0) {
				t.Fatalf("failure charged to wrong track: %v", stage)
			}
			if tc.kind == "checks" && (checks != tc.turns || row.Product == nil) ||
				tc.kind != "checks" && (checks != 0 || row.Product != nil) {
				t.Fatalf("checks=%d product=%+v", checks, row.Product)
			}
			if tc.kind == "execution_failure" && tc.limit == 2 && !strings.Contains(prompts[len(prompts)-1], "WARNING: Repeated issue") {
				t.Fatal("third failure retried without a warning")
			}
		})
	}
}

func TestRetryReviewAndVerificationBudgets(t *testing.T) {
	for _, tc := range []struct {
		name                                            string
		workerTurns, reviewerTurns, reworks, executions int
		state                                           ports.TaskState
		reason                                          ports.ErrorCode
	}{
		{"five-reworks", 6, 6, 5, 0, "completed", ""},
		{"interleaved-failures", 6, 3, 3, 3, "blocked", "WORKER_FAILED"},
		{"verification-reset", 6, 3, 2, 0, "completed", ""},
		{"blocker-resolved", 5, 5, 4, 0, "completed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}}, nil, func(c map[string]any) {
				if tc.name == "interleaved-failures" {
					c["max_attempts"] = 3
				}
			})
			reviewed := 0
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if !strings.Contains(req.Prompt, "fixture-check") {
					t.Fatal("worker prompt lost the frozen command")
				}
				if reviewed > 0 && tc.name != "blocker-resolved" {
					if strings.Count(req.Prompt, fmt.Sprintf("Issue %d", reviewed)) != 1 ||
						!strings.Contains(req.Prompt, "original case and the same frozen comparison case") {
						t.Fatalf("attempt %d lost or duplicated repair coverage for review %d", r.workerCalls, reviewed)
					}
					if tc.name == "verification-reset" && r.workerCalls%2 == 0 && !strings.Contains(req.Prompt, "Failed independent checks") {
						t.Fatal("repair evidence displaced the latest check diagnostic")
					}
				}
				result := worker(req)
				if tc.name == "interleaved-failures" && r.workerCalls%2 == 0 {
					result.Status, result.Summary = ports.WorkerFailed, fmt.Sprintf("error %d", r.workerCalls)
				}
				return result
			}
			r.onCheck = func(ports.ExecRequest) int {
				if tc.name == "verification-reset" && r.workerCalls%2 == 1 {
					return 7
				}
				return 0
			}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				reviewed++
				stage := retryStageOf(t, r)
				if stage["verification_failures"] != float64(0) || stage["category"] != "review_rework" {
					t.Fatalf("check budget still active during review: %v", stage)
				}
				if tc.name == "blocker-resolved" {
					if stage["no_progress_streak"] != float64([]int{0, 0, 1, 0, 1}[reviewed-1]) {
						t.Fatalf("round %d stage=%v", reviewed, stage)
					}
				} else if reviewed > 1 && !strings.Contains(req.Prompt, fmt.Sprintf("Issue %d", reviewed-1)) {
					t.Fatal("review prompt lost the previous blocker")
				}
				if tc.state == "completed" && reviewed == tc.reviewerTurns {
					return regressionVerdict("approve")
				}
				f := regressionFinding("F1")
				f.Title = fmt.Sprintf("Issue %d", reviewed)
				if tc.name != "blocker-resolved" {
					f.ID = fmt.Sprintf("F%d", reviewed)
					f.Evidence = "exception data_integrity fixture\ncause fixture write loses records\nreproduction save changed row\nimpact data loss"
				}
				if tc.name == "blocker-resolved" {
					f.Title = "B"
					if reviewed <= 2 {
						a := regressionFinding("F2")
						a.Title = "A"
						a.RequiredFix = "item other | app.py#handle | fix second branch" + fixtureCases
						return regressionVerdict("request_changes", a, f)
					}
				}
				return regressionVerdict("request_changes", f)
			}
			r.run(t, tc.state, tc.reason)
			stage := retryStageOf(t, r)
			if r.workerCalls != tc.workerTurns || reviewed != tc.reviewerTurns || stage["review_rework_rounds"] != float64(tc.reworks) ||
				stage["max_review_rounds"] != float64(10) || stage["execution_failures"] != float64(tc.executions) {
				t.Fatalf("workers=%d reviewers=%d stage=%v", r.workerCalls, reviewed, stage)
			}
			if tc.state == "completed" && (stage["no_progress_streak"] != float64(0) || stage["repeated_kind"] != nil ||
				stage["progress_made"] != true || len(stage["repeated_items"].([]any)) != 0) {
				t.Fatalf("completed run retained a retry warning: %v", stage)
			}
		})
	}
}

func retryPrepareKind(t *testing.T, r *reviewRegression, kind ports.RunKind) {
	t.Helper()
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	id, err := contract.NewID("run")
	must(t, err)
	r.prep = ports.RunPreparation{Task: row.Summary.Task, RunID: ports.RunID(id), Kind: kind, Worktree: row.Worktree,
		Frozen: row.Spec, ExpectedRowRevision: row.Revision}
	_, err = r.store.PrepareRun(r.ctx, r.prep)
	must(t, err)
}

func TestRetryCLIReviewerDefault(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	r.run(t, "completed", "")
	var output, diagnostic bytes.Buffer
	code := cli.Run(r.ctx, cli.Options{Gateway: r.gw, Host: &host.Services{App: r.app}, Out: &output, Err: &diagnostic},
		[]string{"agent", "reviewer", string(taskOne), "--kind", "codex"})
	if code != 0 {
		t.Fatalf("reviewer CLI exit=%d output=%s %s", code, &output, &diagnostic)
	}
	reply := decode[struct {
		Data struct {
			Reviewer struct {
				MaxReviewRounds int `json:"max_review_rounds"`
			} `json:"reviewer"`
		} `json:"data"`
	}](t, output.Bytes())
	if reply.Data.Reviewer.MaxReviewRounds != 10 {
		t.Fatalf("CLI lost effective reviewer limit: %s", &output)
	}
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if row.Reviewer == nil || row.Reviewer.MaxRounds != 10 || row.Reviewer.Agent.Kind != ports.ProviderCodex {
		t.Fatalf("unexpected reviewer default: %+v", row.Reviewer)
	}
}

func TestRetryReviewerOverrideIsFencedDuringActiveRound(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 1,
		"session_mode": "resume_if_supported"}, nil)
	onWorker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		// Exercise durable storage admission with the same row revision.
		row, err := r.store.Task(r.ctx, taskOne)
		must(t, err)
		cfg, err := contract.ReadFrozenReviewer(ports.JSONDocument(`{"agent":{"kind":"codex"},"allowed_kinds":["codex"],"session_mode":"resume_if_supported","max_review_rounds":3,"checklist":[],"design_docs":[]}`), "")
		must(t, err)
		requireCode(t, r.store.SetReviewer(r.ctx, row, *cfg), ports.ErrBusy)
		return onWorker(req)
	}
	reviews := 0
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		reviews++
		if req.Agent.Kind != ports.ProviderClaude || req.ResumeSessionID != nil {
			t.Fatalf("reviewer binding changed: %+v", req)
		}
		return regressionVerdict("request_changes", regressionFinding("F1"))
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	if reviews != 1 || r.workerCalls != 1 {
		t.Fatalf("active override expanded review round budget: %d / %d", reviews, r.workerCalls)
	}
}
