package runtime

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestConvergenceLiveWithoutDelivery(t *testing.T) {
	var m convergence
	start := time.Now()
	for i := 0; i <= 30; i++ {
		m.check("tool", "unchanged", "completed")
		sample, _ := m.observe(start.Add(time.Duration(i)*time.Minute), "candidate", false)
		want := "observing"
		if i >= 10 {
			want = "report_requested"
		}
		if i >= 20 {
			want = "handoff_requested"
		}
		if i >= 30 {
			want = "takeover_requested"
		}
		if sample.Action != want {
			t.Fatalf("minute %d: %+v", i, sample)
		}
		if signal := m.guidance(); (signal != "") != ((i > 0 && i%10 == 0) || i == 2) || m.guidance() != "" {
			t.Fatalf("wrong signal at %d: %s", i, signal)
		}
	}
	s, _ := m.observe(start.Add(31*time.Minute), "candidate", false)
	if s.Repeats == 0 {
		t.Fatal("duplicate test missed")
	}
	s, _ = m.observe(start.Add(32*time.Minute), "updated", false)
	if s.Action != "observing" || s.Repeats != 0 || s.Changed == nil {
		t.Fatalf("stale progress %+v", s)
	}
	m.check("long", "test", "started")
	s, _ = m.observe(start.Add(72*time.Minute), "updated", false)
	if s.Action != "waiting_test" || m.guidance() != "" {
		t.Fatalf("interrupted live test %+v", s)
	}
	m.check("long", "test", "failed")
	s, _ = m.observe(start.Add(73*time.Minute), "", false)
	if s.Action != "unknown" || s.Failed != 1 {
		t.Fatalf("unexpected gap %+v", s)
	}
	s, _ = m.observe(start.Add(93*time.Minute), "updated", false)
	if s.Unchanged != 0 || s.Action != "observing" {
		t.Fatal("missing observations counted as stagnation")
	}
}
func TestPostgresHandoffRejectsMixedOrForeignGaps(t *testing.T) {
	criteria := []ports.Criterion{{ID: "a7", Kind: ports.CommandCriterion, Checks: [][]string{{"env", "ATO_INTEGRATION_POSTGRES=1", "go", "test"}}}}
	gap := ports.WorkerGap{Category: "missing_evidence", Reason: "verification_missing", Subject: ports.WorkerSubject{Kind: "criterion", Ref: "a7"}, SuggestedAction: "verify"}
	w := ports.WorkerResult{ProtocolVersion: 2, Status: ports.WorkerBlocked, BlockerDetails: &ports.WorkerBlockerDetails{Gaps: []ports.WorkerGap{gap}}}
	if got := postgresSuggestions(w, criteria); len(got) != 1 || got[0] != "a7" {
		t.Fatalf("no handoff %v", got)
	}
	gap.Subject.Ref = "foreign"
	w.BlockerDetails.Gaps = append(w.BlockerDetails.Gaps, gap)
	if postgresSuggestions(w, criteria) != nil {
		t.Fatal("foreign gap accepted")
	}
	gap.Category = "permission"
	gap.Subject.Ref = "a7"
	w.BlockerDetails.Gaps[1] = gap
	if postgresSuggestions(w, criteria) != nil {
		t.Fatal("permission blocker converted into automatic check")
	}
}
