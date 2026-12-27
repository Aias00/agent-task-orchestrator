package observer

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestWorkerActivityBlockNoticeDedupe(t *testing.T) {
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
		if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
			t.Fatal(err)
		}
		if len(ledger.notices) != 1 || ledger.notices[0].Kind != ports.NoticeWatchdog ||
			!strings.Contains(ledger.notices[0].Body, "请核对 worker 阻塞回执和缺失条件") {
			t.Fatalf("deduped blocker notifications = %+v", ledger.notices)
		}
	})
}

func TestFailureNoticeCoverage(t *testing.T) {
	target := "00000000-0000-0000-0000-000000000001"
	for _, state := range []ports.NoticeState{
		ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted,
	} {
		if !coversFailure(ports.Notification{State: state, Target: &target}) {
			t.Errorf("routed %s must suppress duplicate delivery", state)
		}
	}
	for _, state := range []ports.NoticeState{ports.NoticeUnsupported, ports.NoticeCancelled, "unavailable"} {
		if coversFailure(ports.Notification{State: state, Target: &target}) {
			t.Errorf("%s must leave the fallback available", state)
		}
	}
	if coversFailure(ports.Notification{State: ports.NoticePending}) {
		t.Error("an unrouted notice must leave the fallback available")
	}
}
