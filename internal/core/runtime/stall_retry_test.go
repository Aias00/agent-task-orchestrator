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
