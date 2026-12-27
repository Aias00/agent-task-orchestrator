package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// WorkerBlocker projects the receipt belonging to the current settled run.
func WorkerBlocker(view ports.StatusView) *ports.WorkerBlockerReceipt {
	if view.Run == nil || view.Run.Binding.Task.ID != view.Task.Task.ID || view.Run.State != ports.RunSettled ||
		!record.Equal(view.Run.Binding.Task.Generation, view.Task.Task.Generation) || view.Task.ForegroundClosure != nil ||
		view.Task.State != "blocked" && view.Task.State != "waiting_input" {
		return nil
	}
	var wire struct {
		Source  string             `json:"source"`
		Run     ports.RunID        `json:"run_id"`
		Event   ports.EventID      `json:"event_id"`
		Details ports.JSONDocument `json:"details"`
	}
	if json.Unmarshal(publicObject(view.Document)["worker_blocker"], &wire) != nil || wire.Source != "worker" ||
		wire.Run != view.Run.Binding.RunID || wire.Event <= 0 {
		return nil
	}
	details, err := contract.DecodeWorkerBlocker(wire.Details)
	if err != nil {
		return nil
	}
	return &ports.WorkerBlockerReceipt{Source: wire.Source, Run: wire.Run, Event: wire.Event, Details: *details}
}
