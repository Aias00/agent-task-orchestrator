package record

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestParentObservationNoticeIsCurrentAndDeduplicated(t *testing.T) {
	now := time.Now()
	run := ports.RunID("run-fixture")
	for _, backend := range []string{"local", "cluster"} {
		p := Parent{Backend: backend, ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "reconciling", Epoch: 2}, State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{"dag": {"error": Document(`"CLEANUP_BLOCKED"`)}}}
		p.Children = []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "child", ChildName: "dag"}, State: "invalidating", RunID: &run, Document: Document(`{"error":"CLEANUP_BLOCKED","stop_recovery_pending":true}`)}}
		p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final", ChildName: Final}, State: "invalidated"}
		for range 3 {
			p.CaptureParentNotifications(nil, now)
		}
		if len(p.Notifications) != 1 {
			t.Fatalf("%s notices=%d", backend, len(p.Notifications))
		}
		for _, n := range p.Notifications {
			if n.Member != "dag" || !p.noticeCurrent(n, now) {
				t.Fatal("current blocker lost")
			}
			p.Children[0].State = "invalidated"
			p.Children[0].Document = Document(`{"invalidated_by":"storage"}`)
			if p.noticeCurrent(n, now) {
				t.Fatal("stale notice survived")
			}
		}
	}
}
