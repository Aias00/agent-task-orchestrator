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

func TestActionableNoticeSignalDefaultStandalone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		policy := ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationNormal, ModeSource: ports.NotificationLegacyDefault,
			ProgressInterval: time.Minute, StallInterval: time.Minute}
		o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) { return policy, nil }
		o.s = Schedule{Sample: time.Minute, ReadTimeout: time.Second, SendTimeout: time.Second}
		at := time.Now()
		rows.run.StartedAt = &at
		run := rows.run.Binding.RunID
		rows.run.Stage = []byte(`{"stage_id":"verify","turn":1}`)
		sample := func(want int) {
			t.Helper()
			time.Sleep(time.Minute)
			if err := o.sampleTask(t.Context(), rows.row, at); err != nil {
				t.Fatal(err)
			}
			var got int
			for _, n := range ledger.notices {
				if n.Kind == ports.NoticeProgress {
					got++
				}
			}
			if got != want {
				t.Fatalf("progress notices=%d, want %d: %+v", got, want, ledger.notices)
			}
		}
		sample(0)
		rows.run.Stage = []byte(`{"stage_id":"review","turn":1}`)
		rows.checks.LastSettled = &ports.CheckExecution{Task: rows.row.Summary.Task.ID, Run: run, Attempt: 1,
			Result: &ports.CheckExecutionResult{Event: 7, Passed: true}}
		sample(1)
		body := ledger.notices[len(ledger.notices)-1].Body
		if !strings.Contains(body, "宿主检查 passed") || !strings.Contains(body, "审阅结论待定") || strings.Contains(body, "已运行") {
			t.Fatalf("default review milestone: %s", body)
		}
		ledger.notices[len(ledger.notices)-1].State = ports.NoticeUnknown
		o = &Observer{d: o.d, s: o.s}
		rows.checks.LastSettled.Result.Event = 8
		rows.run.Stage = []byte(`{"stage_id":"review","turn":1,"attempts":5,"elapsed_seconds":120}`)
		sample(1)
		policy.Mode, policy.ModeSource = ports.NotificationVerbose, "settings"
		sample(2)
		if body := ledger.notices[len(ledger.notices)-1].Body; !strings.Contains(body, "已运行") || !strings.Contains(body, "执行进程") {
			t.Fatalf("explicit verbose lost diagnostic status: %s", body)
		}
	})
}

func TestActionableNoticeSignalReviewFence(t *testing.T) {
	for _, change := range []string{"implement", "new revision", "still reviewing"} {
		t.Run(change, func(t *testing.T) {
			o, rows, ledger := observerSampleFixture()
			o.s = Schedule{Sample: time.Minute, ReadTimeout: time.Second, SendTimeout: time.Second}
			o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
				return ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationNormal, ModeSource: ports.NotificationLegacyDefault, ProgressInterval: time.Minute}, nil
			}
			run := rows.run.Binding.RunID
			rows.run.Stage = []byte(`{"stage_id":"review","turn":1}`)
			rows.checks.LastSettled = &ports.CheckExecution{Task: rows.row.Summary.Task.ID, Run: run, Attempt: 1,
				Result: &ports.CheckExecutionResult{Event: 7, Passed: true}}
			if err := o.sampleTask(t.Context(), rows.row, time.Now()); err != nil || len(ledger.notices) != 1 {
				t.Fatalf("capture review: %+v, %v", ledger.notices, err)
			}
			box := &memoryOutbox{row: ledger.notices[0]}
			o.d.Sender = senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
				if change != "still reviewing" {
					t.Fatal("stale review reached sender")
				}
				return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: message}, nil
			})
			want := ports.NoticeCancelled
			switch change {
			case "implement":
				rows.run.Stage = []byte(`{"stage_id":"implement","turn":2}`)
			case "new revision":
				rows.row.Revision++
			case "still reviewing":
				want = ports.NoticeSent
			}
			restarted := Observer{d: o.d, s: o.s, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
			restarted.dispatchOutbox(t.Context(), box, false)
			if box.row.State != want {
				t.Fatalf("dispatch before next sample: %+v", box.row)
			}
		})
	}
}

func TestActionableNoticeSignalCurrentVerification(t *testing.T) {
	for _, priorPassed := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			o, rows, ledger := observerSampleFixture()
			policy := ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationNormal, ModeSource: ports.NotificationLegacyDefault,
				ProgressInterval: time.Minute, StallInterval: time.Hour}
			o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) { return policy, nil }
			o.s = Schedule{Sample: time.Minute, ReadTimeout: time.Second, SendTimeout: time.Second}
			at := time.Now()
			id, run := rows.row.Summary.Task.ID, rows.run.Binding.RunID
			rows.run.StartedAt = &at
			rows.run.Stage = []byte(`{"stage_id":"verify","turn":2}`)
			check := &ports.CheckExecution{Task: id, Run: run, Attempt: 1, Result: &ports.CheckExecutionResult{Event: 7, Passed: priorPassed}}
			rows.checks.LastSettled = check
			time.Sleep(time.Minute)
			sample := func(want int) {
				t.Helper()
				if err := o.sampleTask(t.Context(), rows.row, at); err != nil || len(ledger.notices) != want {
					t.Fatalf("expected %d notices, got %+v, error %v", want, ledger.notices, err)
				}
				time.Sleep(time.Millisecond)
			}
			sample(0) // Stage committed before dispatch registration.
			rows.checks.Current = &ports.CheckExecution{Task: id, Run: run, Attempt: 2, State: "running"}
			sample(0)
			legacyBody, _, _ := readSampleDetail(ledger.sample).Milestone(id, run, false)
			if legacyBody == "" {
				t.Fatal("explicit normal mode lost verification detail")
			}
			key := ports.ProgressKey(string(run), at, time.Now(), time.Minute) + ":" + digest(legacyBody)
			ok, err := o.currentProgress(t.Context(), ports.Notification{TaskID: id, DedupeKey: key}, run, policy)
			if err != nil || ok {
				t.Fatalf("legacy pending key bypassed current eligibility: %v %v", ok, err)
			}
			rows.checks.Current = nil
			check.Attempt, check.Result.Event, check.Result.Passed = 2, 12, true
			sample(1)
			if !strings.Contains(ledger.notices[0].Body, "第 2 轮宿主检查 passed，事件 12") {
				t.Fatalf("missing current receipt: %+v", ledger.notices)
			}
			restarted := Observer{d: o.d, s: o.s}
			ok, err = restarted.currentProgress(t.Context(), ledger.notices[0], run, policy)
			if err != nil || !ok {
				t.Fatalf("current receipt lost eligibility: %v %v", ok, err)
			}
		})
	}
}

func TestActionableNoticeSignalLegacyStandalone(t *testing.T) {
	for _, state := range []ports.NoticeState{ports.NoticeSent, ports.NoticeUnknown} {
		t.Run(string(state), func(t *testing.T) {
			o, rows, ledger := observerSampleFixture()
			o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
				return ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationNormal, ProgressInterval: time.Minute}, nil
			}
			now := time.Now()
			id, run := rows.row.Summary.Task.ID, rows.run.Binding.RunID
			rows.run.Stage = []byte(`{"stage_id":"implement","turn":1}`)
			legacy := "ATO 任务 " + string(id) + "，运行 " + string(run) + "，阶段 implement。当前第 1 轮。"
			ledger.notices = []ports.Notification{{Kind: ports.NoticeProgress, State: state, TaskID: id, Target: rows.row.Origin.SessionID,
				CreatedAt: now.Add(-time.Minute), DedupeKey: ports.ProgressKey(string(run), *rows.run.StartedAt, now.Add(-time.Minute), time.Minute) + ":" + digest(legacy)}}
			if err := o.sampleTask(t.Context(), rows.row, now); err != nil || len(ledger.notices) != 1 || ledger.notices[0].State != state {
				t.Fatalf("legacy attempt repeated: %+v, %v", ledger.notices, err)
			}
			rows.run.Stage = []byte(`{"stage_id":"verify","turn":1}`)
			rows.checks.LastSettled = &ports.CheckExecution{Task: id, Run: run, Attempt: 1, Result: &ports.CheckExecutionResult{Event: 11, Passed: true}}
			if err := o.sampleTask(t.Context(), rows.row, now); err != nil || len(ledger.notices) != 2 || !strings.Contains(ledger.notices[1].Body, "passed") {
				t.Fatalf("upgrade swallowed a new verification: %+v, %v", ledger.notices, err)
			}
		})
	}
}
