package presentation

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestIntegratedReliabilityStatus(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", root)
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001"}
	binding := ports.RunBinding{Task: task, RunID: "run-00000000000000000000000000000002", Attempt: 3}
	now := time.Unix(1800000000, 0).UTC()
	reason := ports.ErrorCode("MUTATION_VIOLATION")
	// A repair retains the previous review comparison while the worker runs.
	// A later read-only review can settle before producing another comparison.
	fixture := func(t *testing.T, stageID string, settled bool, edit func(*ports.StatusView, map[string]any)) ports.StatusView {
		t.Helper()
		view := ports.StatusView{
			Task:      ports.TaskSummary{Task: task, State: "running"},
			Run:       &ports.RunRecord{Binding: binding, State: ports.RunRunning},
			Execution: ports.ExecutionView{Current: true, Source: "local_task"},
		}
		fields := map[string]any{
			"run_id": binding.RunID, "stage_id": stageID, "state": "running", "turn": binding.Attempt,
			"review_rework_rounds": 2, "repeated_kind": "review_blocker", "no_progress_streak": 1,
			"repeated_items": []string{"private-finding"},
			"review_blockers": map[string]any{
				"new": 1, "repeated": 2, "no_longer_reported": 0, "evidence_changed": 1,
				"evidence": "private-review-text", "digest": "private-digest",
			},
		}
		if stageID == "implement" {
			fields["convergence"] = map[string]any{
				"observed_at": now, "action": "handoff_requested", "unchanged_seconds": 1200,
				"worker_checks_passed": 3, "repeated_checks": 2, "worker_checks_failed": 1,
				"failed_criterion": "focused", "precheck": "failed", "command": "private-command",
			}
		}
		if settled {
			view.Task.State, view.Task.Blocker = "blocked", &reason
			view.Run.State, view.Run.Outcome, view.Run.Reason = ports.RunSettled, new("blocked"), &reason
			view.Run.FinishedAt = &now
			fields["state"] = "blocked"
			fields["notice_evidence"] = map[string]any{
				"reason": reason, "read_only_failure": "missing_witness", "path": "private-witness",
			}
		}
		if edit != nil {
			edit(&view, fields)
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		view.Run.Stage = raw
		return view
	}
	project := func(t *testing.T, stageID string, settled bool, edit func(*ports.StatusView, map[string]any)) map[string]json.RawMessage {
		t.Helper()
		view := fixture(t, stageID, settled, edit)
		wire, err := json.Marshal(New().Status(view))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(wire, []byte("private-")) || bytes.Contains(wire, []byte(`"notice_evidence"`)) {
			t.Fatalf("private stage data in public status: %s", wire)
		}
		var doc struct {
			Stage map[string]json.RawMessage `json:"stage"`
		}
		if err := json.Unmarshal(wire, &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Stage
	}
	checkReview := func(t *testing.T, stage map[string]json.RawMessage) {
		t.Helper()
		want := ports.ReviewBlockerDelta{New: 1, Repeated: 2, EvidenceChanged: 1}
		var got ports.ReviewBlockerDelta
		if err := json.Unmarshal(stage["review_blockers"], &got); err != nil || got != want || string(stage["review_rework_rounds"]) != "2" ||
			string(stage["repeated_kind"]) != `"review_blocker"` || string(stage["no_progress_streak"]) != "1" {
			t.Fatalf("review comparison or retry history lost: %s (%v)", stage, err)
		}
	}
	t.Run("repair", func(t *testing.T) {
		stage := project(t, "implement", false, nil)
		checkReview(t, stage)
		var got ports.WorkerConvergence
		if err := json.Unmarshal(stage["convergence"], &got); err != nil || !got.Observed.Equal(now) ||
			got.Action != "handoff_requested" || got.Unchanged != 1200 || got.Passed != 3 || got.Repeats != 2 ||
			got.Failed != 1 || got.FailedCriterion != "focused" || got.Preview != "failed" || stage["read_only_failure"] != nil {
			t.Fatalf("running repair: %s (%v)", stage, err)
		}
	})
	t.Run("settled_review", func(t *testing.T) {
		stage := project(t, "review", true, nil)
		checkReview(t, stage)
		if string(stage["read_only_failure"]) != `"missing_witness"` || stage["convergence"] != nil {
			t.Fatalf("settled review: %s", stage)
		}
	})
	t.Run("mismatched_notice_reason", func(t *testing.T) {
		stage := project(t, "review", true, func(_ *ports.StatusView, fields map[string]any) {
			fields["notice_evidence"].(map[string]any)["reason"] = "REVIEW_BLOCKED"
		})
		checkReview(t, stage)
		if stage["read_only_failure"] != nil || stage["convergence"] != nil {
			t.Fatalf("unbound settlement evidence: %s", stage)
		}
	})
	t.Run("invalid_comparison", func(t *testing.T) {
		stage := project(t, "implement", false, func(_ *ports.StatusView, fields map[string]any) {
			fields["review_blockers"].(map[string]any)["evidence_changed"] = 3
		})
		if stage["review_blockers"] != nil || stage["convergence"] == nil {
			t.Fatalf("invalid evidence count affected live observation: %s", stage)
		}
	})
	t.Run("superseded_execution", func(t *testing.T) {
		stage := project(t, "review", true, func(view *ports.StatusView, _ map[string]any) {
			view.Execution.Current = false
		})
		if stage != nil {
			t.Fatalf("superseded stage: %s", stage)
		}
	})
	t.Run("previous_run_stage", func(t *testing.T) {
		// The execution is current, but an older writer left a task-level
		// stage from the prior run. None of its diagnostics bind to this run.
		stage := project(t, "implement", false, func(_ *ports.StatusView, fields map[string]any) {
			fields["run_id"] = "run-00000000000000000000000000000001"
		})
		if stage["convergence"] != nil || stage["review_blockers"] != nil || stage["read_only_failure"] != nil {
			t.Fatalf("previous run diagnostics attributed to %s: %s", binding.RunID, stage)
		}
		if len(stage) != 0 {
			t.Errorf("previous run stage or retry history attributed to %s: %s", binding.RunID, stage)
		}
	})
	for _, tc := range []struct {
		stage, step              string
		streak                   int
		phase, code, responsible string
	}{
		{"implement", "worker", 1, "no_progress", "REPEATED_NO_PROGRESS", "operator"},
		{"review", "reviewer", 0, "review", "REVIEW_RUNNING", "reviewer"},
	} {
		t.Run("resume_"+tc.stage, func(t *testing.T) {
			view := fixture(t, tc.stage, false, func(view *ports.StatusView, fields map[string]any) {
				view.Execution.Activity = ports.ObservationWitnessed
				view.Execution.Explanation.State = "active"
				fields["no_progress_streak"] = tc.streak
				fields["steps"] = []map[string]any{{
					"stage_id": tc.stage, "step_id": tc.step, "state": "running", "attempts": 1,
				}}
				if tc.stage == "review" {
					delete(fields, "repeated_kind")
					delete(fields, "repeated_items")
					delete(fields, "review_rework_rounds")
					delete(fields, "review_blockers")
				}
			})
			// Resume updates the run binding before the task-level stage is replaced.
			current := *view.Run
			current.Binding.RunID = "run-00000000000000000000000000000003"
			resumed := view
			resumed.Run = &current
			p := New()
			for _, api := range []struct {
				name   string
				status func(ports.StatusView) map[string]any
			}{{"Status", p.Status}, {"StatusWithoutAnswers", p.StatusWithoutAnswers}} {
				t.Run(api.name, func(t *testing.T) {
					before := api.status(view)
					after := api.status(resumed)
					stage, _ := before["stage"].(map[string]json.RawMessage)
					if stringValue(stage["stage_id"]) != tc.stage || stage["steps"] == nil {
						t.Fatalf("missing current stage or steps: %s", stage)
					}
					if tc.streak > 0 {
						checkReview(t, stage)
					}
					if inherited, _ := after["stage"].(map[string]json.RawMessage); len(inherited) != 0 {
						t.Errorf("resumed execution inherited stage: %s", inherited)
					}
					execution := after["execution"].(map[string]any)
					if execution["run_id"] != string(current.Binding.RunID) || execution["state"] != "active" || execution["verified"] != true {
						t.Fatalf("lost witnessed execution: %v", execution)
					}
					for _, key := range []string{"progress", "explanation"} {
						old := before[key].(map[string]any)
						if old["phase"] != tc.phase || old["reason_code"] != tc.code || old["responsible"] != tc.responsible {
							t.Fatalf("current %s: %v", key, old)
						}
						got := after[key].(map[string]any)
						if got["phase"] == tc.phase || got["reason_code"] == tc.code || got["responsible"] == "reviewer" {
							t.Errorf("resumed %s inherited phase=%v reason=%v responsible=%v", key, got["phase"], got["reason_code"], got["responsible"])
						}
					}
				})
			}
		})
	}
}
