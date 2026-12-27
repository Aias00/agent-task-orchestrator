package observer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type activityOutbox struct{ parent *record.Parent }

func (o activityOutbox) PendingParentNotices(context.Context) ([]ports.Notification, error) {
	var pending []ports.Notification
	for _, row := range o.parent.Notifications {
		if row.Notice.State == ports.NoticePending {
			pending = append(pending, row.Notice)
		}
	}
	return pending, nil
}

func (o activityOutbox) WithParentNotice(_ context.Context, _ ports.TaskID, _ ports.NoticeID, _ bool,
	fn func(*record.Parent, bool, time.Time) (bool, error)) error {
	_, err := fn(o.parent, true, time.Now().UTC())
	return err
}

func TestParentActivitySummary(t *testing.T) {
	for _, scenario := range []string{"send", "muted", "interval changed", "stop", "completed"} {
		t.Run(scenario, func(t *testing.T) {
			interval := 10 * time.Minute
			now := time.Now().UTC()
			run := ports.RunID("run")
			p := record.Parent{Backend: "local", State: record.Object{"origin": record.Document(`["codex","` + session + `"]`)},
				ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Owner: "@local", Repository: ports.Repository{Key: "fixture"}},
					Status: "running", Epoch: 1}}
			p.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "child", ParentID: &p.Task.ID}, RunID: &run, State: "running"}}
			b, _ := parentactivity.Binding(p.ParentSnapshot, p.Children[0])
			sample := ports.MemberActivity{Binding: b, At: now, ChildLive: true, Stage: "implement", Scan: "complete", Worktree: record.Digest([]byte("fixture")),
				Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace}}}
			created := now.Add(-11 * time.Minute)
			box := record.ParentOutbox{Store: activityOutbox{&p}}
			sends := 0
			o := Observer{s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second}, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}},
				d: Dependencies{
					ParentOutbox: box,
					ParentProgress: func(context.Context) error {
						p.CaptureProgress(created, time.Now().UTC(), interval, ports.NotificationVerbose, nil, sample)
						return nil
					},
					ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) {
						policy := ports.NotificationPolicy{Enabled: true, ProgressInterval: interval}
						switch scenario {
						case "muted":
							policy.Muted = []ports.RepoKey{"fixture"}
						case "interval changed":
							policy.ProgressInterval = 20 * time.Minute
						}
						return policy, nil
					},
					Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
						sends++
						if !strings.Contains(a.Notice.Body, "1 轮全量 race") || strings.Contains(a.Notice.Body, "个包通过") {
							t.Errorf("body %q", a.Notice.Body)
						}
						return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: message}, nil
					}),
				}}
			o.sampleParents(t.Context())
			if scenario == "stop" {
				p.Stop = true
			}
			if scenario == "completed" {
				p.Status = "completed"
			}
			for range 2 {
				o.dispatchOutbox(t.Context(), box, true)
				o.sampleParents(t.Context())
			}
			want := ports.NoticeCancelled
			if scenario == "muted" {
				want = ports.NoticeMuted
			}
			if scenario == "send" {
				want = ports.NoticeSent
			}
			for _, row := range p.Notifications {
				if row.Notice.State != want {
					t.Fatalf("state %+v, want %s", row, want)
				}
			}
			if len(p.Notifications) != 1 || sends > 1 || (sends == 1) != (scenario == "send") {
				t.Fatalf("notices %d, sends %d", len(p.Notifications), sends)
			}
		})
	}
}
