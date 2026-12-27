package observer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestNotificationModeDelivery(t *testing.T) {
	t.Run("standalone checkpoints and restart", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			o, rows, ledger := observerSampleFixture()
			policy := ports.NotificationPolicy{Mode: ports.NotificationQuiet, Enabled: true, ProgressInterval: time.Minute, StallInterval: time.Hour}
			o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) { return policy, nil }
			o.s = Schedule{Sample: time.Minute, ReadTimeout: time.Second, SendTimeout: time.Second}
			start := time.Now()
			rows.run.StartedAt = &start
			rows.run.Stage = []byte(`{"stage_id":"implement","turn":1}`)
			restart := func() {
				o = &Observer{d: o.d, s: o.s, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
			}
			restart()
			sample := func(after time.Duration, count int) {
				t.Helper()
				if after == 0 {
					after = time.Millisecond
				}
				time.Sleep(after)
				if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
					t.Fatal(err)
				}
				if len(ledger.notices) != count || ledger.sample == nil || rows.row.Summary.State != "running" {
					t.Fatalf("history = %+v, Watchdog sample present = %t, task = %s", ledger.notices, ledger.sample != nil, rows.row.Summary.State)
				}
			}
			sends, loseReceipt := 0, false
			o.d.Sender = senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
				sends++
				if loseReceipt {
					return nil, errors.New("fixture lost send reply")
				}
				return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: message}, nil
			})
			deliver := func(i int, want ports.NoticeState, reason ports.ErrorCode) {
				t.Helper()
				box := &memoryOutbox{row: ledger.notices[i]}
				o.dispatchOutbox(t.Context(), box, false)
				if box.row.State != want || (reason != "" && (box.row.Reason == nil || *box.row.Reason != reason)) {
					t.Fatalf("disposition = %+v, want %s %s", box.row, want, reason)
				}
				ledger.notices[i] = box.row
			}

			sample(0, 0)
			sample(time.Minute, 0)
			policy.Mode = ports.NotificationNormal
			sample(0, 1)
			if body := ledger.notices[0].Body; !strings.Contains(body, "阶段 implement") || strings.Contains(body, "已运行") {
				t.Fatalf("normal summary = %q", body)
			}
			deliver(0, ports.NoticeSent, "")
			restart()
			sample(time.Minute, 1)
			rows.run.Stage = []byte(`{"stage_id":"verify","turn":1}`)
			rows.checks.LastSettled = &ports.CheckExecution{Attempt: 1, Result: &ports.CheckExecutionResult{Passed: true, Event: 7}}
			sample(0, 2)
			if body := ledger.notices[1].Body; !strings.Contains(body, "verify") || !strings.Contains(body, "passed，事件 7") {
				t.Fatalf("normal check summary = %q", body)
			}
			loseReceipt = true
			deliver(1, ports.NoticeUnknown, "")
			restart()
			deliver(1, ports.NoticeUnknown, "")
			sample(time.Minute, 2)
			loseReceipt = false
			policy.Mode = ports.NotificationVerbose
			sample(0, 3)
			if body := ledger.notices[2].Body; !strings.Contains(body, "已运行") || !strings.Contains(body, "执行进程") {
				t.Fatalf("verbose detail = %q", body)
			}
			policy.Mode = ports.NotificationNormal
			deliver(2, ports.NoticeMuted, ports.NotificationModeSuppressed)
			sample(0, 3) // A switch cannot reopen a window already used by another mode.
			policy.Mode = ports.NotificationVerbose
			sample(time.Minute, 4)
			deliver(3, ports.NoticeSent, "")
			if sends != 3 {
				t.Fatalf("sends = %d, want 3", sends)
			}
		})
	})

	t.Run("quiet dispositions preserve Watchdog evidence", func(t *testing.T) {
		for _, tc := range []struct {
			kind  ports.NoticeKind
			key   string
			alert string
			want  ports.NoticeState
		}{
			{ports.NoticeWatchdog, "watchdog:alert", ports.WatchdogStalled, ports.NoticeMuted},
			{ports.NoticeWatchdog, "watchdog:alert", executionUnverified, ports.NoticeMuted},
			{ports.NoticeWatchdog, "watchdog:alert", unhandledFailure, ports.NoticeSent},
			{ports.NoticeQuestion, "question:fixture", "", ports.NoticeSent},
			{ports.NoticeFailure, "failure:fixture", "", ports.NoticeSent},
			{ports.NoticeCompletion, "completed:fixture", "", ports.NoticeSent},
			{ports.NoticeStopped, "stopped:fixture", "", ports.NoticeSent},
		} {
			t.Run(string(tc.kind)+tc.alert, func(t *testing.T) {
				now := time.Now()
				ledger := &observerSampleLedger{
					sample: &ports.WatchdogSample{At: now, Detail: []byte(`{"observer_progress":"fixture"}`)},
					alerts: []ports.WatchdogAlert{{ID: "alert", Kind: tc.alert, State: "active", LastSeenAt: now}},
				}
				box := &memoryOutbox{row: ports.Notification{ID: "notice", Kind: tc.kind, DedupeKey: tc.key, State: ports.NoticePending,
					Target: new(session), Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: new(session)}}}
				o := &Observer{d: Dependencies{Outbox: box, Watchdog: ledger, Rows: taskFixture{},
					Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
						return ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationQuiet}, nil
					}, Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
						return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: message}, nil
					})}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second},
					report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
				o.dispatch(t.Context())
				if box.row.State != tc.want || ledger.alerts[0].State != "active" {
					t.Fatalf("delivery = %s, alert = %+v", box.row.State, ledger.alerts[0])
				}
			})
		}
	})

	t.Run("parent checkpoint, authorization and exceptions", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			p := record.Parent{Backend: "cluster", State: record.Object{"origin": record.Document(`["codex","` + session + `"]`)},
				ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 1}}
			p.Children = []ports.ChildSnapshot{
				{Task: ports.TaskBinding{ID: "child", ChildName: "fixture", ParentID: &p.Task.ID}, State: "running"},
			}
			grant := true
			box := record.ParentOutbox{Store: modeParentOutbox{activityOutbox{&p}, &grant}}
			policy := ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationQuiet, ProgressInterval: time.Minute}
			created := time.Now().Add(-time.Minute)
			var sent []ports.Notification
			o := &Observer{d: Dependencies{ParentOutbox: box,
				ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) { return policy, nil },
				Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
					sent = append(sent, a.Notice)
					return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: message}, nil
				})}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second},
				report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
			capture := func(want bool) {
				t.Helper()
				if got := p.CaptureProgress(created, time.Now(), policy.ProgressInterval, policy.Mode, nil); got != want {
					t.Fatalf("capture = %t, want %t under %s", got, want, policy.Mode)
				}
			}
			dispatch := func() { o.dispatchOutbox(ctx, box, true) }
			capture(false)
			policy.Mode = ports.NotificationNormal
			capture(true)
			grant = false
			dispatch()
			for _, row := range p.Notifications {
				if row.Notice.State != ports.NoticeCancelled {
					t.Fatalf("revoked grant disposition = %s", row.Notice.State)
				}
			}
			grant = true
			capture(false)
			time.Sleep(time.Minute)
			capture(true)
			p.Children[0].State = "passed"
			dispatch() // The parent checkpoint moved between capture and send.
			if len(sent) != 0 {
				t.Fatal("stale parent checkpoint was delivered")
			}
			time.Sleep(time.Minute)
			capture(true)
			dispatch()
			if len(sent) != 1 || !strings.Contains(sent[0].Body, "已通过 1/1") {
				t.Fatalf("parent summary = %+v", sent)
			}
			o = &Observer{d: o.d, s: o.s, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
			time.Sleep(time.Minute)
			capture(false)
			policy.Mode = ports.NotificationVerbose
			capture(true)
			policy.Mode = ports.NotificationQuiet
			dispatch()
			p.Children[0].State = "unknown"
			p.CaptureParentNotifications(contract.Codec{}, time.Now())
			dispatch()
			foundUnknown := false
			for _, row := range p.PublicParentNotices() {
				if row["kind"] != ports.NoticeParentUnknown {
					continue
				}
				foundUnknown = true
				if row["state"] != ports.NoticeMuted || row["error"] != ports.NotificationModeSuppressed {
					t.Fatalf("unknown parent disposition = %+v", row)
				}
			}
			if !foundUnknown {
				t.Fatal("unknown parent exception is missing from the outbox audit")
			}
			p.Children[0].State = "waiting_input"
			p.CaptureParentNotifications(contract.Codec{}, time.Now())
			dispatch()
			p.Children[0].State = "blocked"
			p.CaptureParentNotifications(contract.Codec{}, time.Now())
			dispatch()
			dispatch()
			if len(sent) != 3 || sent[1].Kind != ports.NoticeParentInput || sent[2].Kind != ports.NoticeParentBlocked {
				t.Fatalf("quiet parent deliveries = %+v", sent)
			}
		})
	})
}

type modeParentOutbox struct {
	activityOutbox
	grant *bool
}

func (o modeParentOutbox) WithParentNotice(_ context.Context, _ ports.TaskID, _ ports.NoticeID, authorize bool,
	fn func(*record.Parent, bool, time.Time) (bool, error)) error {
	_, err := fn(o.parent, !authorize || *o.grant, time.Now().UTC())
	return err
}

func TestNotificationModeRecheckedAfterTargetVerification(t *testing.T) {
	mode := ports.NotificationVerbose
	now := time.Now()
	box := &memoryOutbox{row: ports.Notification{ID: "fixture", Kind: ports.NoticeProgress, State: ports.NoticePending,
		Target: new(session), Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: new(session)},
		DedupeKey: ports.ProgressKey("run", now.Add(-time.Minute), now, time.Minute)}}
	o := &Observer{d: Dependencies{Outbox: box,
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, Mode: mode, ProgressInterval: time.Minute}, nil
		},
		Sender: modeSwitchSender{verify: func() { mode = ports.NotificationQuiet }, senderFunc: func(context.Context, ports.NoticeAttempt) (*ports.QueueReceipt, error) {
			t.Fatal("quiet mode changed before the durable send fence")
			return nil, nil
		}}}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second},
		report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
	o.dispatch(t.Context())
	if box.row.State != ports.NoticeMuted || box.row.Reason == nil || *box.row.Reason != ports.NotificationModeSuppressed {
		t.Fatalf("post-verification disposition = %+v", box.row)
	}
}

type modeSwitchSender struct {
	senderFunc
	verify func()
}

func (s modeSwitchSender) VerifyTarget(context.Context, string) (bool, error) {
	s.verify()
	return true, nil
}
