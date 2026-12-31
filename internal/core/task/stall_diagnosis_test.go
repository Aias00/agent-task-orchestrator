package task

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type stallExample struct {
	ID     string
	Name   string
	Facts  StallFacts
	Expect struct {
		Category    string
		Action      string `json:"recommended_action"`
		Attribution string
		Constraints []string
		Budget      StallBudget `json:"remaining_budget"`
	}
}

func stallExamples(t *testing.T) []stallExample {
	t.Helper()
	raw, err := os.ReadFile("../../../testdata/parity/stall_diagnosis.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var examples []stallExample
	if err := dec.Decode(&examples); err != nil {
		t.Fatal(err)
	}
	return examples
}

func stallFixture(t *testing.T, id string) StallFacts {
	t.Helper()
	for _, tc := range stallExamples(t) {
		if tc.ID == id {
			return tc.Facts
		}
	}
	t.Fatalf("missing parity case %q", id)
	return StallFacts{}
}

func TestStallParity(t *testing.T) {
	for _, tc := range stallExamples(t) {
		t.Run(tc.Name, func(t *testing.T) {
			raw, err := json.Marshal(tc.Facts)
			if err != nil {
				t.Fatal(err)
			}
			d := DiagnoseStall(tc.Facts)
			w := tc.Expect
			if d.Category != w.Category || d.RecommendedAction != w.Action ||
				w.Attribution != "" && d.Attribution != w.Attribution || len(d.AlternativeActions) != 0 {
				t.Errorf("got %s/%s/%s (%v, %v), expected %+v", d.Category, d.RecommendedAction, d.Attribution, d.Constraints, d.Missing, w)
			}
			for _, c := range w.Constraints {
				if !slices.Contains(d.Constraints, c) {
					t.Errorf("missing %s in %v", c, d.Constraints)
				}
			}
			b := d.RemainingBudget
			for k, pair := range map[string][2]*int{
				"review":       {b.ReviewLeft, w.Budget.ReviewLeft},
				"execution":    {b.ExecutionLeft, w.Budget.ExecutionLeft},
				"verification": {b.VerificationLeft, w.Budget.VerificationLeft},
			} {
				if pair[1] != nil && !ports.Equal(pair[0], pair[1]) {
					t.Errorf("unexpected %s budget: %+v", k, b)
				}
			}
			for range 3 {
				next, err := json.Marshal(DiagnoseStall(tc.Facts))
				if err != nil {
					t.Fatal(err)
				}
				first, err := json.Marshal(d)
				if err != nil || !bytes.Equal(first, next) {
					t.Fatal("unstable projection")
				}
			}
			after, err := json.Marshal(tc.Facts)
			if err != nil || !bytes.Equal(after, raw) {
				t.Fatal("mutated input")
			}
		})
	}
}

func TestStallLimitsAndPriorities(t *testing.T) {
	for _, tc := range []struct {
		name             string
		base             string
		change           func(*StallFacts)
		category, action string
	}{
		{"unversioned", "review", func(f *StallFacts) { f.Binding.Revision = nil }, "reconcile_first", "reconcile_state"},
		{"wrong phase", "review", func(f *StallFacts) { f.Stage = "verify" }, "reconcile_first", "reconcile_state"},
		{"stale streak", "review", func(f *StallFacts) { f.Retry.Progress = pointer(true) }, "reconcile_first", "reconcile_state"},
		{"wrong dispatch", "execution", func(f *StallFacts) { f.Author.Ref.Dispatch++ }, "execution_loop", stallInspect},
		{"manual hold", "review", func(f *StallFacts) { f.Question = stallFixture(t, "both-limits").Question }, "review_loop", stallInspect},
		{"zero", "review", func(f *StallFacts) { f.Retry.MaxNoProgress = pointer(0) }, "unknown", stallInspect},
		{"absent", "review", func(f *StallFacts) { f.Retry.MaxNoProgress = nil }, "unknown", stallInspect},
		{"below", "review", func(f *StallFacts) { f.Retry.Streak = pointer(1) }, "unknown", stallInspect},
		{"below running", "review", func(f *StallFacts) { f.Retry.Streak = pointer(1); f.State = "running"; f.Reason = "" }, "not_stalled", "none"},
		{"no pause", "review", func(f *StallFacts) { f.Reason = "REVIEW_BLOCKED" }, "unknown", stallInspect},
		{"budget missing", "review", func(f *StallFacts) { f.Retry.MaxReviewRounds = nil }, "review_loop", stallInspect},
		{"no card", "both-limits", func(f *StallFacts) { f.Question = nil }, "review_loop", stallInspect},
		{"other card", "both-limits", func(f *StallFacts) { f.Question.Kind = "clarification" }, "review_loop", stallInspect},
		{"stale card", "both-limits", func(f *StallFacts) { f.Question.Ref.Run = "stale" }, "reconcile_first", "reconcile_state"},
		{"overrun", "both-limits", func(f *StallFacts) { f.Retry.ReviewReworks = pointer(9) }, "review_loop", stallInspect},
		{"historical", "both-limits", func(f *StallFacts) { f.Historical = true }, "review_loop", "none"},
		{"verify only", "review", func(f *StallFacts) { f.VerificationOnly = true }, "review_loop", stallInspect},
		{"execution spent", "execution", func(f *StallFacts) { f.Retry.ExecutionFailures = pointer(5) }, "execution_loop", stallInspect},
		{"execution unknown", "execution", func(f *StallFacts) { f.SessionFault = false }, "execution_loop", stallInspect},
		{"worker isolated", "execution", func(f *StallFacts) { f.SessionFault = false; f.PersistentWorkerFault = true }, "execution_loop", stallTakeover},
		{"identity absent", "execution", func(f *StallFacts) { f.Author.ID = "" }, "execution_loop", stallSession},
		{"no cause", "first", func(f *StallFacts) { f.State = "blocked" }, "unknown", stallInspect},
		{"terminal", "review", func(f *StallFacts) { f.State = "completed" }, "not_stalled", "none"},
		{"execution uncertain", "review", func(f *StallFacts) { f.Reason = ports.ErrExecutionUnknown }, "reconcile_first", "reconcile_state"},
		{"input uncertain", "review", func(f *StallFacts) { f.Uncertainty = ports.ErrInputDeliveryUnknown }, "reconcile_first", "reconcile_state"},
		{"snapshot", "review", func(f *StallFacts) { f.Missing = []StallGap{{Scope: "binding", Critical: true}} }, "reconcile_first", "reconcile_state"},
		{"trace gap after refresh", "review", func(f *StallFacts) { f.Missing = []StallGap{{Scope: "trace", Reason: "gap"}} }, "review_loop", stallSession},
		{"history clipped", "review", func(f *StallFacts) { f.Missing = []StallGap{{Scope: "history", Reason: "truncated"}} }, "review_loop", stallInspect},
		{"retry reads depleted", "parent", func(f *StallFacts) { f.Revalidation.Next = nil }, "environment", stallInspect},
		{"bad binding", "parent", func(f *StallFacts) { f.Revalidation.Last = ports.ErrBindingChanged }, "reconcile_first", "reconcile_state"},
		{"product changed", "parent", func(f *StallFacts) { f.Binding.Product = "other" }, "reconcile_first", "reconcile_state"},
		{"dependency hold", "review", func(f *StallFacts) {
			f.DependencyHold = true
			f.WaitingFor = []ports.DependencyExplanation{{TaskID: "upstream", State: "blocked"}}
		}, "dependency_wait", "none"},
		{"recovered", "parent", func(f *StallFacts) { f.LastRevalidation = f.Revalidation; f.Revalidation = nil; f.State = "completed" }, "not_stalled", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stallFixture(t, tc.base)
			tc.change(&f)
			d := DiagnoseStall(f)
			if d.Category != tc.category || d.RecommendedAction != tc.action || len(d.AlternativeActions) != 0 || d.Attribution != ports.VerificationUnknown {
				t.Fatalf("%s: %s/%s gaps %v", tc.base, d.Category, d.RecommendedAction, d.Missing)
			}
			if tc.name == "overrun" && (*d.RemainingBudget.ReviewLeft != 0 || !slices.ContainsFunc(d.Missing, func(g StallGap) bool { return g.Scope == "review_budget" })) {
				t.Fatal("budget inconsistency hidden")
			}
		})
	}
}
