package runtime

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestStallReviewTrack(t *testing.T) {
	var track retryTrack
	track.MaxNoProgress = 2
	first := ports.Finding{Severity: "blocker", File: "a.go", Category: "logic", Title: "Straße  Index"}
	again := first
	again.Title = " STRASSE\tindex "
	other := first
	other.Category = "coverage"
	note := first
	note.Severity = "major"
	for i, tc := range []struct {
		findings []ports.Finding
		streak   int
	}{
		{[]ports.Finding{first, note}, 0},
		{[]ports.Finding{again, other}, 1},
		{[]ports.Finding{first, other}, 2},
		{[]ports.Finding{again}, 0},
		{[]ports.Finding{first}, 1},
		{[]ports.Finding{note}, 0},
	} {
		track.reviewFailure(tc.findings)
		if track.Streak != tc.streak || track.Progress != (tc.streak == 0) || track.repeatedLimit() != (tc.streak >= 2) {
			t.Fatalf("round %d: %+v", i+1, track.retryStage)
		}
		if tc.streak > 0 && (track.RepeatedKind == nil || *track.RepeatedKind != "review_blocker") {
			t.Fatalf("round %d: missing repeated kind", i+1)
		}
	}
	if task.ReviewBlockerKey(task.StallBlocker{Title: first.Title}).Title != "strasse index" {
		t.Fatal("review key differs from runtime Unicode case folding")
	}
}

func TestBlockerDeltaAfterResume(t *testing.T) {
	var track retryTrack
	prior := ports.Finding{Severity: "blocker", Title: "First", Category: "logic", File: "main.go"}
	same := prior
	same.Title = " FIRST "
	old := prior
	old.File = "previous.go"
	added := prior
	added.File = "new.go"
	track.reviewFailure([]ports.Finding{prior, old})
	if track.ReviewDelta != nil {
		t.Fatal("restored baseline is not a new comparison")
	}
	track.reviewFailure([]ports.Finding{same, same, added})
	want := ports.ReviewBlockerDelta{New: 1, Repeated: 1, NoLongerReported: 1}
	if track.ReviewDelta == nil || *track.ReviewDelta != want || track.Streak != 0 {
		t.Fatalf("%+v", track)
	}
}

func TestReviewReadOnlyEvidence(t *testing.T) {
	before, after := ports.SHA256("before"), ports.SHA256("after")
	for _, tc := range []struct {
		w    ports.MutationWitness
		err  error
		want string
	}{
		{ports.MutationWitness{Before: before, State: ports.ObservationWitnessed, After: &after}, invalid(ports.ErrProductChanged), "fingerprint_changed"},
		{ports.MutationWitness{Before: before, State: ports.ObservationUnknown}, invalid(ports.ErrInvalidEvidence), "verification_error"},
		{ports.MutationWitness{Before: before, State: ports.ObservationWitnessed}, nil, "missing_witness"},
		{ports.MutationWitness{Before: after, State: ports.ObservationWitnessed, After: &after}, nil, "baseline_mismatch"},
	} {
		if got := readOnlyFailure(before, tc.w, tc.err); got != tc.want {
			t.Fatalf("%s want %s", got, tc.want)
		}
	}
}

func TestReviewEvidenceDeltaDoesNotResetStreak(t *testing.T) {
	var track retryTrack
	a := ports.Finding{Severity: "blocker", Title: "same", Evidence: "first"}
	b := a
	b.Evidence = "second"
	track.reviewFailure([]ports.Finding{a, b})
	track.reviewFailure([]ports.Finding{b, a, b})
	if track.ReviewDelta.EvidenceChanged != 0 || track.ReviewDelta.Repeated != 1 {
		t.Fatal(track.ReviewDelta)
	}
	b.Evidence = "third"
	track.reviewFailure([]ports.Finding{a, b})
	if track.ReviewDelta.EvidenceChanged != 1 || track.ReviewDelta.Repeated != 1 || track.Streak != 2 {
		t.Fatalf("delta %+v streak %d", track.ReviewDelta, track.Streak)
	}
}
