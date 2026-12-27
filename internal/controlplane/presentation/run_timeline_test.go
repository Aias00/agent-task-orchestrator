package presentation

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestTimelineFiltersUnsafeNodeReceipt(t *testing.T) {
	run := ports.RunID("run-fixture")
	receipt := ports.WorkerBlockerReceipt{Source: "worker", Run: run, Event: 13,
		Details: ports.WorkerBlockerDetails{Version: 1, Category: "missing_evidence",
			Missing: []string{"Repository config contained password=fixture-value"}}}
	event := ports.TimelineEvent{Kind: "worker_finished", ID: receipt.Event, RunID: &run, WorkerBlocker: &receipt}
	page := ports.TimelinePage{Events: []ports.TimelineEvent{event}, Event: &event}
	out := timelineFields(page)
	listed, exact := out["events"].([]ports.TimelineEvent)[0], out["event"].(ports.TimelineEvent)
	if listed.ID != event.ID || exact.ID != event.ID || listed.WorkerBlocker != nil || exact.WorkerBlocker != nil {
		t.Fatal("public timeline did not remove the unsafe receipt while preserving its event")
	}
	receipt.Details.Missing = []string{"launchId"}
	out = timelineFields(page)
	listed, exact = out["events"].([]ports.TimelineEvent)[0], out["event"].(ports.TimelineEvent)
	if listed.WorkerBlocker == nil || exact.WorkerBlocker == nil {
		t.Fatal("public timeline removed a valid node receipt")
	}
}
