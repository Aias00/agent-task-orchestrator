package observer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestActionableNoticeEvidenceObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		start := time.Now()
		if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(ledger.notices, func(n ports.Notification) bool { return n.Kind == ports.NoticeFailure }) {
			t.Fatal("quiet process was treated as failed")
		}
		time.Sleep(time.Minute)
		reason := ports.ErrorCode("WORKER_BLOCKED")
		rows.run.State, rows.run.Reason = ports.RunSettled, &reason
		rows.row.Summary.State, rows.row.Summary.Blocker = "blocked", &reason
		rows.row.Revision++
		rows.run.Outcome, rows.run.FinishedAt = new("blocked"), new(time.Now())
		rows.run.Stage, _ = json.Marshal(map[string]any{
			"run_id": rows.run.Binding.RunID, "state": "blocked", "stage_id": "implement",
			"notice_evidence": ports.NoticeEvidence{Reason: reason, Worker: "postgres_evidence"},
		})
		if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
			t.Fatal(err)
		}
		if len(ledger.notices) != 1 || ledger.notices[0].Kind != ports.NoticeWatchdog ||
			!strings.Contains(ledger.notices[0].Body, "PostgreSQL") || !strings.Contains(ledger.notices[0].Body, "主控") {
			t.Fatalf("missing watchdog evidence: %+v", ledger.notices)
		}
	})
}
