package integrationtests

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func pendingReviewBudget(t *testing.T, r *reviewRegression) ports.Question {
	t.Helper()
	open := "open"
	questions, err := r.store.Questions(r.ctx, &r.prep.Task.ID, &open)
	must(t, err)
	if len(questions) != 1 || questions[0].Kind != ports.ReviewBudgetQuestion || questions[0].Occurrence == nil {
		t.Fatalf("missing review decision: %+v", questions)
	}
	return questions[0]
}

func TestReviewBudgetDecisions(t *testing.T) {
	for _, action := range []string{"grant", "panel-grant", "stop"} {
		t.Run(action, func(t *testing.T) {
			cfg := map[string]any{"agent": map[string]any{"kind": "codex"}}
			if action != "grant" {
				cfg = regressionGroup(false)
			}
			cfg["max_review_rounds"] = 1
			r := newReviewRegression(t, cfg, nil)
			usePanelsLauncher(r)
			fixes := map[string]bool{}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				var findings []ports.Finding
				for i := 1; i <= 5; i++ {
					id := fmt.Sprintf("F%d", i)
					if req.Binding.MemberID != nil {
						id += "-" + *req.Binding.MemberID
					}
					f := regressionFinding(id)
					f.Title += " " + id
					f.RequiredFix = "item empty " + id + " | app.py#handle | Handle the missing input for " + id
					fixes[f.RequiredFix] = true
					f.RequiredFix += fixtureCases
					findings = append(findings, f)
				}
				return regressionVerdict("request_changes", findings...)
			}
			r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
			q := pendingReviewBudget(t, r)
			for _, s := range []string{"round 1", "limit of 1", "checks passed", "findings", "Fix condition"} {
				if !strings.Contains(q.Text, s) {
					t.Fatalf("decision missing %q: %s", s, q.Text)
				}
			}
			requireReply(t, panelsCLI(t, r, "resume", string(taskOne), "--foreground"), ports.ErrNotResumable)
			if action == "stop" {
				for range 2 {
					requireReply(t, panelsCLI(t, r, "stop", string(taskOne), "--request-id", "budget-stop"), "")
				}
				row, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				question, err := r.store.Question(r.ctx, q.ID)
				must(t, err)
				if row.Summary.State != "stopped" || question.State != "superseded" {
					t.Fatalf("stop left %s/%s", row.Summary.State, question.State)
				}
				_, err = r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Target: ports.TaskTarget{TaskID: taskOne}, Expected: &ports.ResumeBinding{Run: q.RunID, OnlyIfBlocked: true}})
				requireCode(t, err, ports.ErrStaleRequest)
				return
			}
			requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", "+51"), ports.ErrUsage)
			answer := " 2 "
			if action == "panel-grant" {
				answer = "+2"
			}
			for range 2 {
				requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", answer, "--request-id", "budget-answer"), "")
			}
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if r.workerCalls == 2 {
					if !strings.Contains(req.Prompt, "For each previous blocker ID") {
						t.Fatal("resume lost per-blocker repair guidance")
					}
					for fix := range fixes {
						if !strings.Contains(req.Prompt, fix) {
							t.Errorf("first resumed worker prompt missing %q", fix)
						}
					}
				}
				return worker(req)
			}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				if r.workerCalls == 3 {
					return regressionVerdict("approve")
				}
				_, after, _ := strings.Cut(req.Prompt, "Previous blocker findings to re-verify\n")
				line, _, _ := strings.Cut(after, "\n")
				prev := decode[[]map[string]string](t, []byte(line))[1]
				f := regressionFinding(prev["id"])
				f.Title, f.RequiredFix = prev["title"], prev["required_fix"]
				return regressionVerdict("request_changes", f)
			}
			for range 2 {
				requireReply(t, panelsCLI(t, r, "resume", string(taskOne), "--foreground", "--request-id", "budget-resume"), "")
			}
			row, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			if row.Summary.State != "completed" || r.workerCalls != 3 {
				t.Fatalf("granted rounds produced %s after %d workers", row.Summary.State, r.workerCalls)
			}
		})
	}
}

func TestReviewContinuationAfterInterruptedRepair(t *testing.T) {
	for _, panel := range []bool{false, true} {
		t.Run(fmt.Sprintf("panel=%t", panel), func(t *testing.T) {
			cfg := map[string]any{"agent": map[string]any{"kind": "codex"}}
			if panel {
				cfg = regressionGroup(false)
			}
			cfg["max_review_rounds"] = 3
			r := newReviewRegression(t, cfg, nil)
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if r.workerCalls == 3 {
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
				}
				if r.workerCalls == 4 && !strings.Contains(req.Prompt, "blocked-path-2") {
					t.Fatal("resumed worker lost the last repair request")
				}
				return worker(req)
			}
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				if r.workerCalls == 4 {
					if req.Binding.Round != 1 || !strings.Contains(req.Prompt, "Targeted re-review") ||
						!strings.Contains(req.Prompt, "blocked-path-2") || strings.Contains(req.Prompt, "advisory-only") ||
						strings.Contains(req.Prompt, "Paths changed since the previous review") {
						t.Fatal("resumed reviewer lost targeted scope or conflated advisories with blockers")
					}
				}
				f := regressionFinding(fmt.Sprintf("security%d", r.workerCalls))
				f.Title = fmt.Sprintf("blocked-path-%d", r.workerCalls)
				f.Category = "security"
				f.Evidence = "exception authorization fixture\ncause unguarded fixture read\nreproduction read private record\nimpact disclosed data"
				n := regressionFinding("advice")
				n.Severity, n.Evidence = "major", "advisory-only"
				return regressionVerdict("request_changes", f, n)
			}
			r.run(t, "stopped", "STOPPED")
			retryPrepareKind(t, r, ports.RunResume)
			r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
			q := pendingReviewBudget(t, r)
			if r.workerCalls != 4 || !strings.Contains(q.Text, "round 3 reached the limit of 3") || !strings.Contains(q.Text, "blocked-path-4") {
				t.Fatalf("resume reset the budget or dropped new security evidence: %d calls, %s", r.workerCalls, q.Text)
			}
		})
	}
}

func TestReviewContinuationExhaustedStopAndGrant(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 4, "auto_rework_limit": 1}, nil)
	usePanelsLauncher(r)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		return regressionVerdict("request_changes", regressionFinding("F1"))
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	requireReply(t, panelsCLI(t, r, "stop", string(taskOne)), "")
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	q := pendingReviewBudget(t, r)
	if r.workerCalls != 1 || !strings.Contains(q.Text, "No worker dispatched") {
		t.Fatalf("stop/resume granted extra work: %d %s", r.workerCalls, q.Text)
	}
	requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", "+2"), "")
	retryPrepareKind(t, r, ports.RunResume)
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 3 {
			_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
			must(t, err)
		}
		return worker(req)
	}
	r.run(t, "stopped", "STOPPED")
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	q = pendingReviewBudget(t, r)
	if r.workerCalls != 4 || !strings.Contains(q.Text, "round 3 reached the limit of 3") {
		t.Fatalf("interrupted grant was lost or replayed: %d %s", r.workerCalls, q.Text)
	}
}
