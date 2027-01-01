package parent

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestConvergenceOnlyForConfirmedCurrentAlert(t *testing.T) {
	now := time.Now()
	w := &ports.WatchdogSample{Task: ports.TaskBinding{ID: "child"}, At: now, Run: &ports.RunBinding{RunID: "run"}}
	alerts := []ports.WatchdogAlert{{ID: "alert", TaskID: "child", Kind: ports.WatchdogStalled, State: "active", RunID: &w.Run.RunID, LastSeenAt: now}}
	fields := record.Object{"stall_ready": record.Document("true")}
	c := ports.WorkerConvergence{Action: "takeover_requested", Observed: now, Unchanged: 1800}
	check := func(want string) {
		t.Helper()
		if err := fields.Set("convergence", c); err != nil {
			t.Fatal(err)
		}
		if got := takeoverAlert(w, fields, alerts); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	check("alert")
	c.Tests = 1
	check("")
	c.Tests = 0
	alerts[0].LastSeenAt = now.Add(-time.Minute)
	check("")
	alerts[0].LastSeenAt = now
	alerts[0].State = "resolved"
	check("")
}
