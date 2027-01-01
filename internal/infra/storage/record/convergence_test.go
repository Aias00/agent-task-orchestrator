package record

import (
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestConvergenceParentStallNotice(t *testing.T) {
	for _, backend := range []string{"local", "cluster"} {
		for _, scenario := range []string{"current", "recovered", "expired", "replaced", "stopped", "revoked", "other-run"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				now := time.Now()
				run := ports.RunID("run")
				child := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "child", ChildName: "step"}, State: "running", RunID: &run, Generation: 2}
				p := Parent{Backend: backend, ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 1, Children: []ports.ChildSnapshot{child}},
					State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{"step": {}}}
				sample := ports.WorkerActivity{Task: "child", Run: run, Generation: &child.Generation, At: now, TakeoverAlert: "alert-" + strings.Repeat("a", 32)}
				if err := p.Nodes["step"].Set("worker_activity", sample); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					p.CaptureParentNotifications(nil, now)
				}
				if len(p.Notifications) != 1 {
					t.Fatalf("expected single notice %v", p.Notifications)
				}
				store := &activityNoticeStore{parent: &p, now: now, allow: true}
				box := ParentOutbox{Store: store}
				for _, n := range p.Notifications {
					if n.Notice.Kind != ports.NoticeWatchdog || !strings.Contains(n.Notice.Body, "接管") || n.Notice.TaskID != "parent" || n.Member != "step" {
						t.Fatal("wrong parent notice")
					}
					claim, err := box.Claim(t.Context(), n.Notice)
					if err != nil || claim == nil {
						t.Fatalf("claim %+v, %v", claim, err)
					}
					switch scenario {
					case "recovered":
						delete(p.Nodes["step"], "worker_activity")
					case "expired":
						sample.At = now.Add(-2 * time.Minute)
						if err := p.Nodes["step"].Set("worker_activity", sample); err != nil {
							t.Fatal(err)
						}
					case "replaced":
						p.Children[0].Generation++
					case "other-run":
						other := ports.RunID("other")
						p.Children[0].RunID = &other
					case "stopped":
						p.Stop = true
					case "revoked":
						store.allow = false
					}
					attempt, err := box.Begin(t.Context(), *claim, nil)
					if err != nil || (attempt != nil) != (scenario == "current") {
						t.Fatalf("attempt %+v err %v", attempt, err)
					}
				}
			})
		}
	}
}
