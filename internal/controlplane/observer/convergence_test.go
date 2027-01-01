package observer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestConvergenceParentDelivery(t *testing.T) {
	for _, mode := range []ports.NotificationMode{ports.NotificationQuiet, ports.NotificationNormal} {
		run := ports.RunID("run")
		p := record.Parent{Backend: "local", State: record.Object{"origin": record.Document(`["codex","` + session + `"]`)}, Nodes: map[string]record.Object{"step": {}},
			ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 1}}
		p.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "child", ChildName: "step"}, State: "running", RunID: &run}}
		a := ports.WorkerActivity{Task: "child", Run: run, Generation: new(ports.Generation), At: time.Now(), TakeoverAlert: "alert-" + strings.Repeat("a", 32)}
		if err := p.Nodes["step"].Set("worker_activity", a); err != nil {
			t.Fatal(err)
		}
		box := record.ParentOutbox{Store: activityOutbox{&p}}
		sent := 0
		o := &Observer{d: Dependencies{ParentOutbox: box, ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, Mode: mode}, nil
		}, Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
			sent++
			return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: message}, nil
		})}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second}, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
		for range 2 {
			p.CaptureParentNotifications(nil, time.Now())
			o.dispatchOutbox(t.Context(), box, true)
		}
		if len(p.Notifications) != 1 || mode == ports.NotificationNormal && sent != 1 || mode == ports.NotificationQuiet && sent != 0 {
			t.Fatalf("mode=%s sent=%d", mode, sent)
		}
	}
}

func TestConvergenceAlertDespiteToolOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		o.s.Sample = time.Minute
		o.d.Policy = func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true, StallInterval: 30 * time.Minute}, nil
		}
		o.d.Activity = func(ports.TaskID, ports.RunID) *time.Time { now := time.Now(); return &now }
		start := time.Now()
		o.report.StartedAt = &start
		rows.run.Child = &ports.ProcessIdentity{PID: 421, Birth: "fixture"}
		for i := 0; i <= 65; i++ {
			c := &workerConvergence{Observed: time.Now(), Action: "observing", Unchanged: i * 60}
			if i >= 30 {
				c.Action = "takeover_requested"
			}
			if i >= 32 {
				c.Action = "waiting_test"
				c.Tests = 1
			}
			rows.run.Stage, _ = json.Marshal(stageFacts{ID: "implement", Turn: 1, Convergence: c})
			if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
				t.Fatal(err)
			}
			want := 0
			if i >= 30 {
				want = 1
			}
			if len(ledger.notices) != want {
				t.Fatalf("minute %d notices=%d expected %d", i, len(ledger.notices), want)
			}
			time.Sleep(time.Minute)
		}
		if ledger.alerts[0].State != "resolved" || rows.row.Stop {
			t.Fatal("observed test did not release stall or changed task control")
		}
	})
}
