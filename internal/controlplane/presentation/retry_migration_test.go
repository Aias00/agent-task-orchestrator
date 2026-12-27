package presentation

import (
	"fmt"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRetryTerminalWatchdogNeedsMatchingCleanSample(t *testing.T) {
	now := time.Unix(4600, 0)
	binding := ports.TaskBinding{ID: "task-retry"}
	run := ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: "run-retry"}, State: ports.RunSettled}
	for _, tc := range []struct {
		name                string
		state, sampled      ports.TaskState
		age                 time.Duration
		revision            ports.Revision
		error               bool
		alert, notice, want string
	}{
		{"completed-fresh", "completed", "completed", 0, 2, false, "", "", "settled"},
		{"completed-old", "completed", "completed", time.Hour, 2, false, "", "", "settled"},
		{"stopped-old", "stopped", "stopped", time.Hour, 2, false, "", "", "settled"},
		{"unavailable", "completed", "completed", time.Hour, 2, true, "", "", "stale"},
		{"wrong-revision", "completed", "completed", time.Hour, 1, false, "", "", "awaiting_sample"},
		{"active-sample", "completed", "running", time.Hour, 2, false, "", "", "stale"},
		{"different-terminal-sample", "completed", "stopped", time.Hour, 2, false, "", "", "stale"},
		{"resolved", "completed", "completed", time.Hour, 2, false, "resolved", "sent", "settled"},
		{"active", "completed", "completed", time.Hour, 2, false, "active", "sent", "stale"},
		{"undelivered", "completed", "completed", time.Hour, 2, false, "resolved", "pending", "stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := ports.TaskRecord{Revision: 2, Summary: ports.TaskSummary{Task: binding, State: tc.state}}
			sample := ports.WatchdogSample{Task: binding, Run: &run.Binding, At: now.Add(-tc.age), Revision: tc.revision,
				State: ports.ObservationWitnessed, Detail: []byte(fmt.Sprintf(`{"status":%q,"sample_unavailable":%v}`, tc.sampled, tc.error))}
			var alerts []ports.WatchdogAlert
			if tc.alert != "" {
				alerts = append(alerts, ports.WatchdogAlert{State: tc.alert, NotificationState: tc.notice})
			}
			if got := Watchdog(row, &run, &sample, alerts, ports.ObserverReport{}, now)["state"]; got != tc.want {
				t.Fatalf("watchdog state=%v, want %v", got, tc.want)
			}
		})
	}
}
