package task

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func stallRecheck(t *testing.T) StallFacts {
	t.Helper()
	f := stallFixture(t, "review")
	f.Binding.Run, f.Binding.Dispatch, f.Binding.Attempt = "recheck", 0, 1
	f.VerificationOnly = true
	ref := StallEvidenceRef{StallBinding: f.Binding, Source: "review", Round: 1, Event: 40}
	f.Reviews = []StallReview{{Ref: ref, Producer: f.Rounds[2].Ref, Complete: true, Blockers: []StallBlocker{{File: "new.go", Title: "rejected"}}}}
	f.Reviewers = append(f.Reviewers, StallParticipant{ID: "second", Ref: ref})
	return f
}

func TestStallSeparateReview(t *testing.T) {
	f := stallFixture(t, "review")
	d := stallResult(t, f, "review_loop", stallSession)
	if len(d.OpenBlockers) != 1 || d.AttemptDeltas[2].ReviewRef.Run != "run" {
		t.Fatal("ordinary verdict lost")
	}
	f = stallRecheck(t)
	d = stallResult(t, f, "review_loop", stallInspect)
	if d.Author == nil || d.Author.Ref.Run != "run" || d.Binding.Run != "recheck" ||
		len(d.AttemptDeltas) != 1 || d.AttemptDeltas[0].Ref.Dispatch != 30 || len(d.ReviewHistory) != 2 ||
		d.ReviewHistory[0].Ref.Run != "run" || d.ReviewHistory[1].Ref.Run != "recheck" || d.ReviewHistory[1].Ref.Round != 1 ||
		d.AttemptDeltas[0].ReviewRef.Dispatch != 0 || !slices.Equal(d.OpenBlockers, f.Reviews[0].Blockers) {
		t.Fatal("production mixed with independent review")
	}
	f.Reviews[0].Blockers = nil
	f.Reviews[0].Ref.Group = 7
	f.Reviewers[1].Ref.Group = 7
	d = DiagnoseStall(f)
	if len(d.OpenBlockers) != 0 || len(d.ReviewHistory) != 2 || len(d.ReviewParticipants) != 2 ||
		d.ReviewHistory[1].Ref.Group != 7 || d.ReviewHistory[1].Ref.Run != "recheck" || len(d.ReviewHistory[0].Blockers) != 1 {
		t.Fatal("approval lost review provenance or kept stale findings")
	}
}

func TestStallChangedRecheck(t *testing.T) {
	f := stallRecheck(t)
	f.Binding.Product = "replacement"
	f.Reviews[0].Ref.Product = f.Binding.Product
	f.Reviewers[1].Ref = f.Reviews[0].Ref
	// A changed product observed during recheck has no producing run or
	// attempt. Keep the old production records in the input.
	f.Reviews[0].Producer = StallEvidenceRef{}
	f.Reviews[0].Blockers = []StallBlocker{{Title: "DRIFT"}}
	d := DiagnoseStall(f)
	if len(d.AttemptDeltas) != 0 || d.Author != nil || len(d.ReviewHistory) != 1 ||
		d.ReviewHistory[0].Ref != f.Reviews[0].Ref || d.ReviewHistory[0].Producer != (StallEvidenceRef{}) ||
		!slices.Equal(d.OpenBlockers, f.Reviews[0].Blockers) || hasStallGap(d, "verdict_unavailable") ||
		!slices.Equal(d.ReviewParticipants, f.Reviewers[1:]) {
		t.Fatalf("lost dispatchless verdict or inherited old product evidence: %+v", d)
	}

	newProducer := f.Rounds[2]
	newProducer.Ref.Run, newProducer.Ref.Product = "producer-2", "replacement"
	newProducer.Ref.Dispatch = 35
	newProducer.ReviewComplete, newProducer.Blockers = false, nil
	f.Rounds = append(f.Rounds, newProducer)
	f.Reviews[0].Producer = newProducer.Ref
	d = DiagnoseStall(f)
	if d.Author != nil || len(d.ReviewHistory) != 1 || len(d.ReviewParticipants) != 1 ||
		d.ReviewParticipants[0].ID != "second" || !slices.Equal(d.OpenBlockers, f.Reviews[0].Blockers) {
		t.Fatal("unrelated producer or findings crossed product boundary")
	}
}

func TestStallReviewContinuation(t *testing.T) {
	f := stallFixture(t, "review")
	f.Continuation = &ports.ReviewContinuation{RunID: "run", ProductID: "c", Used: 3}
	f.Binding.Run, f.Binding.Attempt, f.Binding.Dispatch, f.Binding.Product = "resume", 1, 0, ""
	f.Reason = "REVIEW_CHANGES_REQUESTED"
	f.Retry.MaxReviewRounds = pointer(3)
	f.Question = stallFixture(t, "both-limits").Question
	f.Question.Ref.Run = f.Binding.Run
	d := stallResult(t, f, "review_loop", "decide_review_budget")
	if d.Question.Ref.Run != "resume" || d.Author == nil || d.Author.Ref.Run != "run" ||
		len(d.OpenBlockers) != 1 || d.AttemptDeltas[2].Ref.Product != "c" {
		t.Fatal("lost previous feedback at limit")
	}
	f.Continuation.ProductID = "unlinked"
	if d := DiagnoseStall(f); d.Author != nil || len(d.OpenBlockers) > 0 {
		t.Fatal("broken link")
	}
	f.Continuation.ProductID = "c"
	f.Binding.Generation = pointer(ports.Generation(3))
	if d := DiagnoseStall(f); d.Author != nil || len(d.OpenBlockers) > 0 {
		t.Fatal("crossed generation")
	}
	f.Binding.Generation = nil
	f.State, f.Reason = "running", ""
	f.Retry.MaxReviewRounds = pointer(4)
	f.Question.Closed = true
	f.Binding.Product, f.Binding.Dispatch = "fresh", 40
	f.Author.Ref.StallBinding = f.Binding
	f.Rounds = append(f.Rounds, StallRound{Ref: f.Author.Ref, PreviousDispatch: 30, Before: "c", After: "d", Files: []string{"new.go"}, DiffComplete: true, ReviewComplete: true})
	late := f.Author.Ref
	late.Run, late.Round = "unrelated", 1
	f.Reviews = []StallReview{{Ref: late, Producer: f.Author.Ref, Complete: true, Blockers: f.Rounds[2].Blockers}}
	d = stallResult(t, f, "not_stalled", "none")
	if d.Question != nil || d.Author == nil || d.Author.Ref.Run != "resume" || len(d.OpenBlockers) != 0 ||
		d.AttemptDeltas[3].Ref.Dispatch != 40 || !hasStallGap(d, "unbound_verdict") {
		t.Fatal("old question or late verdict replaced current attempt")
	}
}

func TestStallVerdictGaps(t *testing.T) {
	f := stallFixture(t, "review")
	f.Retry.Streak = pointer(0)
	f.Retry.RepeatedKind = ""
	f.Reason = "REVIEW_CHANGES_REQUESTED"
	f.Rounds[0].ReviewComplete = false
	f.Rounds = f.Rounds[:1]
	f.Binding = f.Rounds[0].Ref.StallBinding
	f.Binding.Revision = pointer(ports.Revision(1))
	if d := DiagnoseStall(f); !hasStallGap(d, "incomplete_verdict") || d.AttemptDeltas[0].ReviewComplete {
		t.Fatal("missing initial verdict hidden")
	}
	f = stallFixture(t, "review")
	f.Retry.Streak = pointer(0)
	f.Retry.RepeatedKind = ""
	f.Reason = "REVIEW_CHANGES_REQUESTED"
	f.Rounds[2].ReviewComplete = false
	f.Rounds[2].Blockers = nil
	d := DiagnoseStall(f)
	if !hasStallGap(d, "incomplete_verdict") || d.AttemptDeltas[2].ReviewComplete || len(d.OpenBlockers) != 1 {
		t.Fatal("unconfirmed tail treated as approval")
	}
	f.Rounds[2].ReviewComplete = true
	f.Rounds[1].ReviewComplete = false
	d = DiagnoseStall(f)
	if !hasStallGap(d, "incomplete_verdict") || len(d.AttemptDeltas[2].Resolved) != 0 || len(d.AttemptDeltas[1].Resolved) != 0 {
		t.Fatal("gap resolved a blocker")
	}
	f.Rounds[1].ReviewComplete = true
	d = DiagnoseStall(f)
	if hasStallGap(d, "incomplete_verdict") || len(d.AttemptDeltas[2].Resolved) != 1 || len(d.OpenBlockers) != 0 {
		t.Fatal("complete verdict ignored")
	}
}

func TestStallParticipationGaps(t *testing.T) {
	for _, id := range []string{"at-limit", "both-limits"} {
		d := DiagnoseStall(stallFixture(t, id))
		if !hasStallGap(d, "review_participants_missing") || d.RecommendedAction != "decide_review_budget" {
			t.Fatal(id)
		}
	}
	f := stallRecheck(t)
	f.Reviewers = f.Reviewers[:1]
	d := DiagnoseStall(f)
	if len(d.ReviewParticipants) != 1 || d.ReviewParticipants[0].Ref.Run != "run" ||
		!slices.ContainsFunc(d.Missing, func(g StallGap) bool {
			return g.Reason == "review_participants_missing" && g.Ref != nil && g.Ref.Run == "recheck" && g.Ref.Round == 1
		}) {
		t.Fatal("incomplete participant list hidden")
	}
	f.Historical = true
	f.Reviewers = nil
	if d := DiagnoseStall(f); d.RecommendedAction != "none" || !hasStallGap(d, "review_participants_missing") {
		t.Fatal("historical participation gap lost")
	}
}

func TestStallSameBlocker(t *testing.T) {
	f := stallFixture(t, "review")
	stallResult(t, f, "review_loop", stallSession)
	b := StallBlocker{File: "src/b.go", Category: "logic", Title: "additional"}
	for i := 1; i < 3; i++ {
		f.Rounds[i].Blockers = append(f.Rounds[i].Blockers, b)
	}
	f.Rounds[2].Files = []string{b.File}
	d := stallResult(t, f, "review_loop", stallInspect)
	if len(d.AttemptDeltas[1].Added) != 1 || d.AttemptDeltas[1].Touched[0].File != "src/a.go" || d.AttemptDeltas[2].Touched[0] != b {
		t.Fatal("crossed blocker keys")
	}
	f.Rounds[2].Files = []string{"src/a.go"}
	stallResult(t, f, "review_loop", stallSession)
	f.Rounds[2].Blockers = f.Rounds[2].Blockers[:1]
	f.Retry.Progress = pointer(true)
	f.Retry.Streak = pointer(0)
	f.Retry.RepeatedKind = ""
	f.State, f.Reason = "running", ""
	d = stallResult(t, f, "not_stalled", "none")
	last := d.AttemptDeltas[2]
	if len(last.Resolved) != 1 || last.Resolved[0] != b || last.TouchesBlocker == nil || !*last.TouchesBlocker ||
		len(d.OpenBlockers) != 1 || ReviewBlockerKey(d.OpenBlockers[0]) != last.Touched[0] {
		t.Fatal("partial progress lost independent touch facts")
	}
}

func stallEarlierGap(t *testing.T) StallFacts {
	t.Helper()
	f := stallFixture(t, "review")
	first := f.Rounds[0]
	first.Ref.Attempt, first.Ref.Dispatch, first.Ref.Product = 1, 5, "x"
	first.Blockers = []StallBlocker{{File: "x.go", Title: "previous"}}
	first.After = "x"
	f.Rounds[0].PreviousDispatch = 5
	f.Rounds = append([]StallRound{first}, f.Rounds...)
	for i := range f.Rounds {
		f.Rounds[i].Ref.Attempt = ports.Attempt(i + 1)
	}
	f.Author.Ref.Attempt, f.Binding.Attempt = 4, 4
	f.Retry.ReviewReworks, f.Retry.MaxReviewRounds = pointer(4), pointer(5)
	return f
}

func TestStallScopedEvidence(t *testing.T) {
	for _, kind := range []string{"review_blocker", "checks"} {
		f := stallEarlierGap(t)
		if kind == "checks" {
			f.Stage, f.Retry.RepeatedKind = "verify", kind
			f.Retry.VerificationFailures, f.Retry.MaxAttempts = pointer(3), pointer(5)
			f.RepairEligible = true
		}
		d := stallResult(t, f, repeatedCategory(kind), stallSession)
		if !slices.ContainsFunc(d.Missing, func(g StallGap) bool { return g.Scope == "diff" && g.Ref != nil && g.Ref.Dispatch == 10 }) {
			t.Fatal("earlier gap lost")
		}
		f.Rounds[3].DiffComplete = false
		stallResult(t, f, repeatedCategory(kind), stallInspect)
		f.Rounds[3].DiffComplete = true
		for i := 2; i < 4; i++ {
			f.Rounds[i].Before, f.Rounds[i].After, f.Rounds[i].Files = "a", "a", nil
		}
		d = stallResult(t, f, repeatedCategory(kind), stallTakeover)
		if !hasStallGap(d, "incomplete_comparison") {
			t.Fatal("old gap hidden")
		}
		f.Missing = []StallGap{{Scope: "history", Reason: "truncated"}}
		stallResult(t, f, repeatedCategory(kind), stallInspect)
	}
}

func TestStallExecutionGaps(t *testing.T) {
	f := stallFixture(t, "execution")
	old := f.Author.Ref
	old.Dispatch, old.Attempt = 1, 1
	f.Missing = []StallGap{{Scope: "history", Ref: &old, Reason: "clipped"}}
	stallResult(t, f, "execution_loop", stallSession)
	f.SessionFault, f.PersistentWorkerFault = false, true
	stallResult(t, f, "execution_loop", stallTakeover)
	f.Missing = []StallGap{{Scope: "identity", Reason: "author_unconfirmed"}}
	stallResult(t, f, "execution_loop", stallTakeover)
	for _, scope := range []string{"history", "execution"} {
		f.Missing = []StallGap{{Scope: scope, Ref: &f.Author.Ref, Reason: "clipped"}}
		stallResult(t, f, "execution_loop", stallInspect)
	}
}
