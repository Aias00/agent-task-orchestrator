package record

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type activityNoticeStore struct {
	parent *Parent
	now    time.Time
	allow  bool
}

func (s *activityNoticeStore) PendingParentNotices(context.Context) ([]ports.Notification, error) {
	panic("unexpected pending read")
}

func (s *activityNoticeStore) WithParentNotice(_ context.Context, _ ports.TaskID, _ ports.NoticeID, _ bool,
	fn func(*Parent, bool, time.Time) (bool, error)) error {
	_, err := fn(s.parent, s.allow, s.now)
	return err
}

func TestParentActivitySummary(t *testing.T) {
	const interval = 10 * time.Minute
	now := time.Now().UTC()
	created := now.Add(-11 * time.Minute)
	for _, name := range []string{"current", "replacement", "expired", "stop", "revoked"} {
		t.Run(name, func(t *testing.T) {
			p := Parent{Backend: "cluster", ParentSnapshot: ports.ParentSnapshot{
				Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 2},
				State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}}
			run := ports.RunID("run")
			p.Children = []ports.ChildSnapshot{
				{Task: ports.TaskBinding{ID: "child", ParentID: &p.Task.ID}, RunID: &run, Generation: 2, State: "running"},
				{Task: ports.TaskBinding{ID: "queued"}, State: "queued"},
			}
			b, _ := parentactivity.Binding(p.ParentSnapshot, p.Children[0])
			count := 7
			s := ports.MemberActivity{Binding: b, At: now, ChildLive: true, Stage: "verify", Scan: "complete", Worktree: Digest([]byte("worktree")),
				Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace}, {Kind: ports.GoTestFullRace, LastEventAt: &now, PackagesPassed: &count}}}
			render := func(snapshot ports.ParentSnapshot, _ time.Time) string {
				return "checkpoint " + snapshot.Children[0].State
			}
			if !p.ProgressDue(created, now, interval, ports.NotificationVerbose) || !p.CaptureProgress(created, now, interval, ports.NotificationVerbose, render, s) ||
				p.ProgressDue(created, now, interval, ports.NotificationVerbose) || p.CaptureProgress(created, now, interval, ports.NotificationVerbose, render, s) {
				t.Fatal("one capture per window required")
			}
			store := &activityNoticeStore{parent: &p, now: now, allow: true}
			box := ParentOutbox{Store: store, Render: render}
			for _, n := range p.Notifications {
				if !strings.Contains(n.Notice.Body, "2 轮全量 race") || !strings.Contains(n.Notice.Body, "7 个包通过") ||
					!strings.Contains(n.Notice.Body, "并行全量 race") {
					t.Fatalf("captured body %q", n.Notice.Body)
				}
				claim, err := box.Claim(t.Context(), n.Notice)
				if err != nil || claim == nil {
					t.Fatalf("claim %+v %v", claim, err)
				}
				switch name {
				case "replacement":
					p.Children[0].Generation++
				case "expired":
					store.now = now.Add(time.Minute)
				case "stop":
					p.Stop = true
				case "revoked":
					store.allow = false
				}
				a, err := box.Begin(t.Context(), *claim, nil)
				if err != nil {
					t.Fatal(err)
				}
				if name == "stop" || name == "revoked" {
					if a != nil || p.Notifications[n.Notice.ID].Notice.State != ports.NoticeCancelled {
						t.Fatalf("delivery escaped fence %+v", a)
					}
					return
				}
				if a == nil || !strings.Contains(a.Notice.Body, "checkpoint running") || !strings.Contains(a.Notice.Body, "1 项处于运行状态，1 项排队") ||
					strings.Contains(a.Notice.Body, "7 个包通过") != (name == "current") {
					t.Fatalf("delivery %+v", a)
				}
				if p.Notifications[n.Notice.ID].Progress != nil {
					t.Fatal("delivery retained private samples")
				}
			}
		})
	}
}
