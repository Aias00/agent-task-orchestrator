package observer

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestInterventionNoticeStallContinuity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, StallInterval: time.Minute, ProgressInterval: 0}, nil
		}
		var activity *time.Time
		o.d.Activity = func(ports.TaskID, ports.RunID) *time.Time { return activity }
		start := time.Now()
		o.report.StartedAt = &start
		sample := func(after time.Duration, want int) {
			t.Helper()
			time.Sleep(after)
			if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
				t.Fatal(err)
			}
			if len(ledger.notices) != want {
				t.Fatalf("notices=%+v, want %d", ledger.notices, want)
			}
			for _, n := range ledger.notices {
				if n.Kind != ports.NoticeWatchdog || !strings.Contains(n.Body, "仍存活，长时间无可见进展") {
					t.Fatalf("unexpected notice %+v", n)
				}
			}
			if rows.run.State != ports.RunRunning || rows.row.Stop {
				t.Fatal("stall changed execution state")
			}
		}
		sample(0, 0)
		sample(o.s.Sample, 0)
		sample(3*o.s.Sample, 0) // a gap larger than the comparable cadence
		sample(o.s.Sample, 0)
		sample(o.s.Sample, 1)
		notice := ledger.notices[0]
		fresh, err := o.watchdogNoticeState(t.Context(), notice, ports.NotificationPolicy{Mode: ports.NotificationVerbose})
		if err != nil || fresh != ports.NoticeClaimed {
			t.Fatalf("fresh stall cannot dispatch: %s %v", fresh, err)
		}

		time.Sleep(10 * time.Minute)
		stale, err := o.watchdogNoticeState(t.Context(), notice, ports.NotificationPolicy{Mode: ports.NotificationVerbose})
		if err != nil || stale != ports.NoticePending {
			t.Fatalf("stale stall could dispatch: %s %v", stale, err)
		}
		ledger.notices[0].State = ports.NoticeUnknown
		start = time.Now()
		o = &Observer{d: o.d, s: o.s}
		o.report.StartedAt = &start
		sample(0, 1)
		sample(o.s.Sample, 1)
		sample(o.s.Sample, 1)
		if ledger.alerts[0].ID != strings.TrimPrefix(notice.DedupeKey, "watchdog:") {
			t.Fatal("restart replaced the same quiet occurrence")
		}

		// A real output marker closes the episode. A later quiet period gets
		// its own alert even within the same run.
		activity = new(time.Now())
		sample(o.s.Sample, 1)
		if ledger.alerts[0].State != "resolved" {
			t.Fatalf("activity did not resolve stall: %+v", ledger.alerts)
		}
		sample(o.s.Sample, 1)
		sample(o.s.Sample, 2)
		if ledger.notices[1].DedupeKey == notice.DedupeKey {
			t.Fatal("distinct quiet episode reused its delivery")
		}
	})
}
