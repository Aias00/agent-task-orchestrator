package presentation

import (
	"reflect"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestObserverStopAndRestartQualifyOnlyCurrentSamples(t *testing.T) {
	start, now := time.Unix(90, 0), time.Unix(101, 0)
	task := ports.TaskBinding{ID: "task-fixture"}
	binding := ports.RunBinding{Task: task, RunID: "run-fixture"}
	row := ports.TaskRecord{Revision: 1, Summary: ports.TaskSummary{Task: task, State: "running"}}
	run := ports.RunRecord{Binding: binding, State: ports.RunRunning}
	sample := ports.WatchdogSample{Revision: 1, Task: task, Run: &binding, At: time.Unix(100, 0),
		State: ports.ObservationWitnessed, Detail: []byte(`{"status":"running","execution":"active","observer_started_at":90,"interval_seconds":30}`)}
	project := func(report ports.ObserverReport, at time.Time) map[string]any {
		t.Helper()
		return Watchdog(row, &run, &sample, nil, report, at)["observation"].(map[string]any)
	}
	running := project(ports.ObserverReport{Current: true, StartedAt: &start, Heartbeat: &now}, now)
	if running["state"] != "active" || running["current"] != true {
		t.Fatalf("running observer did not qualify its sample: %+v", running)
	}
	stopped := project(ports.ObserverReport{}, now.Add(time.Second))
	if stopped["state"] != "observer_unavailable" || stopped["current"] != false || !reflect.DeepEqual(stopped["last_sample"], running["last_sample"]) {
		t.Fatalf("observer stop erased or qualified evidence: %+v", stopped)
	}
	restart := now.Add(2 * time.Second)
	report := ports.ObserverReport{Current: true, StartedAt: &restart, Heartbeat: &restart}
	restarted := project(report, restart.Add(time.Second))
	if restarted["state"] != "unknown" || restarted["current"] != false || !reflect.DeepEqual(restarted["last_sample"], running["last_sample"]) {
		t.Fatalf("new observer qualified prior instance evidence: %+v", restarted)
	}
	sample.At = restart
	sample.Detail = []byte(`{"status":"running","execution":"active","observer_started_at":103,"interval_seconds":30}`)
	if current := project(report, restart.Add(time.Second)); current["state"] != "active" || current["current"] != true {
		t.Fatalf("new observer could not qualify its own sample: %+v", current)
	}
}
