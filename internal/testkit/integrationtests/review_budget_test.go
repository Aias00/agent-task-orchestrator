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
					f.RequiredFix = "Handle the missing input for " + id
					fixes[f.RequiredFix] = true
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
					for fix := range fixes {
						if !strings.Contains(req.Prompt, fix) {
							t.Errorf("first resumed worker prompt missing %q", fix)
						}
					}
				}
				return worker(req)
			}
			r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
				if r.workerCalls == 3 {
					return regressionVerdict("approve")
				}
				return regressionVerdict("request_changes", regressionFinding("F2"))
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
