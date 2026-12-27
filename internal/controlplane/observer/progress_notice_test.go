package observer

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestProgressNoticeSyntheticTimeline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		o.s.Sample = time.Minute
		at := time.Now()
		rows.run.StartedAt = &at
		rows.run.Stage = []byte(`{"stage_id":"implement","turn":1,"attempts":1}`)
		o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, ProgressInterval: 3 * time.Minute}, nil
		}
		sample := func(start time.Time) {
			t.Helper()
			if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
				t.Fatal(err)
			}
		}
		check := func(count int, fragments ...string) {
			t.Helper()
			rows := slices.DeleteFunc(slices.Clone(ledger.notices), func(n ports.Notification) bool { return n.Kind != ports.NoticeProgress })
			if len(rows) != count {
				t.Fatalf("got %d progress notices, want %d: %+v", len(rows), count, rows)
			}
			for _, fragment := range fragments {
				if !strings.Contains(rows[count-1].Body, fragment) {
					t.Fatalf("missing %q in %q", fragment, rows[count-1].Body)
				}
			}
		}
		sample(at)
		time.Sleep(time.Minute)
		sample(at)
		check(0)
		time.Sleep(2 * time.Minute)
		sample(at)
		check(1, "quiet", "进程 存活", "第 1 轮", "implement")
		rows.run.Stage = []byte(`{"stage_id":"verify","turn":1,"attempts":1}`)
		prior := &ports.CheckExecution{Attempt: 1, Result: &ports.CheckExecutionResult{Event: 7}}
		rows.checks.LastSettled = prior
		time.Sleep(2 * time.Minute)
		sample(at)
		check(1)
		time.Sleep(time.Minute)
		sample(at)
		check(2, "第 1 轮 failed", "事件 7", "本轮宿主检查 已结算")
		rows.run.Stage = []byte(`{"stage_id":"verify","turn":2,"attempts":2}`)
		rows.checks.Current = &ports.CheckExecution{State: "running", Attempt: 2}
		time.Sleep(3 * time.Minute)
		sample(at)
		check(3, "第 2 轮，阶段 verify", "第 1 轮 failed", "本轮宿主检查 running")
		o = &Observer{d: o.d, s: o.s}
		time.Sleep(time.Minute)
		sample(time.Now())
		check(3)
		rows.run.State = ports.RunSettled
		rows.row.Summary.State = "completed"
		time.Sleep(5 * time.Minute)
		sample(at)
		check(3)
	})
}
