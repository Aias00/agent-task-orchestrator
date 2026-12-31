package task

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStallReviewHistory(t *testing.T) {
	review := stallFixture(t, "review")
	d := DiagnoseStall(review)
	if len(d.ReviewParticipants) != 1 || d.ReviewParticipants[0].ID != "reviewer" || len(d.OpenBlockers) != 1 ||
		len(d.AttemptDeltas) != 3 || len(d.AttemptDeltas[1].Added) != 0 || len(d.AttemptDeltas[1].Resolved) != 0 {
		t.Fatalf("issue equality or participation lost: %+v", d)
	}
	for _, tc := range []struct {
		name   string
		change func(*StallFacts)
		action string
	}{
		{"empty trees", stallEmptyRepairs, stallTakeover},
		{"different file", func(f *StallFacts) { f.Rounds[1].Files = []string{"src/b.go"} }, stallInspect},
		{"unknown after", func(f *StallFacts) { f.Rounds[2].After = "" }, stallInspect},
		{"gap", func(f *StallFacts) { f.Rounds[1].DiffComplete = false }, stallInspect},
		{"metadata gap", func(f *StallFacts) { f.Rounds[1].Files = nil }, stallInspect},
		{"not adjacent", func(f *StallFacts) { f.Rounds[1].PreviousDispatch = 0 }, stallInspect},
		{"attempt skipped", func(f *StallFacts) { f.Rounds[1].Ref.Attempt = 9 }, stallInspect},
		{"wrong generation", func(f *StallFacts) { f.Rounds[1].Ref.Generation = pointer(ports.Generation(2)) }, stallInspect},
		{"wrong product", func(f *StallFacts) { f.Binding.Product = "unrelated"; f.Author.Ref.Product = "unrelated" }, stallInspect},
		{"unknown verdict", func(f *StallFacts) { f.Rounds[1].ReviewComplete = false }, stallInspect},
		{"missing author", func(f *StallFacts) { f.Author = nil }, stallSession},
		{"unconfirmed reviewer", func(f *StallFacts) { f.Reviewers[0].ID = "" }, stallSession},
		{"unrelated reviewer", func(f *StallFacts) { f.Reviewers[0].Ref.Product = "outside" }, stallInspect},
		{"anonymous reviewer", func(f *StallFacts) { f.Reviewers = nil }, stallSession},
		{"mixed category", func(f *StallFacts) { f.Rounds[1].Blockers[0].Category = "coverage" }, stallInspect},
		{"mixed file", func(f *StallFacts) { f.Rounds[1].Blockers[0].File = "src/B.go" }, stallInspect},
		{"new issue", func(f *StallFacts) {
			f.Rounds[2].Blockers = append(f.Rounds[2].Blockers, StallBlocker{File: "b.go", Title: "new"})
		}, stallSession},
		{"partial resolution", func(f *StallFacts) {
			f.Rounds[1].Blockers = append(f.Rounds[1].Blockers, StallBlocker{File: "b.go", Title: "new"})
		}, stallInspect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stallFixture(t, "review")
			tc.change(&f)
			d := DiagnoseStall(f)
			if d.RecommendedAction != tc.action || d.Attribution != "unknown" {
				t.Fatalf("action %s, missing %v", d.RecommendedAction, d.Missing)
			}
			if tc.name == "partial resolution" && len(d.AttemptDeltas[2].Resolved) != 1 {
				t.Fatal("resolution missing")
			}
			if tc.name == "new issue" && len(d.AttemptDeltas[2].Added) != 1 {
				t.Fatal("addition missing")
			}
			if tc.name == "unknown verdict" && len(d.AttemptDeltas[2].Resolved) != 0 {
				t.Fatal("gap resolved a blocker")
			}
		})
	}
}

func stallEmptyRepairs(f *StallFacts) {
	for i := range f.Rounds[1:] {
		r := &f.Rounds[i+1]
		r.Before, r.After, r.Files = "a", "a", nil
	}
}

func TestStallRecheckIdentities(t *testing.T) {
	f := stallFixture(t, "review")
	f.Binding.Run = "recheck"
	f.VerificationOnly = true
	second := f.Reviewers[0]
	second.ID = "independent-person"
	second.Ref.Run = "recheck"
	f.Reviewers = append(f.Reviewers, second)
	d := DiagnoseStall(f)
	if d.Author == nil || d.Author.Ref.Run != "run" || len(d.ReviewParticipants) != 2 ||
		d.ReviewParticipants[0].Ref.Run != "run" || d.ReviewParticipants[1].ID != second.ID || d.RecommendedAction != stallInspect {
		t.Fatalf("lost cross-run identity or suggested repair: %+v", d)
	}
}

func TestStallCheckDiffAdvice(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		empty, eligible, spent bool
		action                 string
	}{
		{"no changes", true, false, false, stallTakeover},
		{"changes only", false, false, false, stallInspect},
		{"eligible", false, true, false, stallSession},
		{"exhausted", true, true, true, stallInspect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stallFixture(t, "review")
			f.Retry.RepeatedKind = "checks"
			f.Retry.VerificationFailures = pointer(3)
			f.Retry.MaxAttempts = pointer(5)
			f.Stage = "verify"
			f.RepairEligible = tc.eligible
			if tc.empty {
				stallEmptyRepairs(&f)
			}
			if tc.spent {
				f.Retry.MaxAttempts = pointer(3)
			}
			d := DiagnoseStall(f)
			if d.Category != "check_loop" || d.RecommendedAction != tc.action || d.Attribution != "unknown" {
				t.Fatalf("%s: %+v", tc.name, d)
			}
		})
	}
}
