package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// ManualAcceptanceState classifies the manual acceptance dimension separately
// from execution completion and target-branch delivery observation.
func ManualAcceptanceState(row ports.TaskRecord, active *ports.RunRecord) string {
	if !task.HasManualCriteria(row.Spec) {
		return "not_required"
	}
	if task.NeedsManualAcceptance(string(row.Summary.State), row.Summary.Blocker) {
		return "pending"
	}
	if row.Summary.State != "completed" || row.Summary.Blocker != nil || row.Stop || active == nil || active.Stop ||
		active.State != ports.RunSettled || active.Binding.Task.ID != row.Summary.Task.ID ||
		!task.StandaloneDecisionRunMatches(row, active.Binding.RunID) ||
		row.Product.Run.RunID != active.Binding.RunID && active.Kind != ports.RunHostGit {
		return "unknown"
	}
	if task.ManualDecisionPending(row, active.Binding.RunID) {
		return "pending"
	}
	if task.ManualActionPending(row) {
		return "unknown"
	}
	return "accepted"
}

// BuildDeliveryReminders projects stored remote_delivery receipts into
// read-only delivery reminders. Tasks with no declared delivery intent return
// nil so they never produce reminders.
func BuildDeliveryReminders(receipts []ports.RemoteDeliveryReceipt, executionState string, manualAcceptance string) []ports.RemoteDeliveryReminder {
	if len(receipts) == 0 {
		return nil
	}
	if executionState == "" {
		executionState = "unknown"
	}
	if manualAcceptance == "" {
		manualAcceptance = "unknown"
	}
	out := make([]ports.RemoteDeliveryReminder, 0, len(receipts))
	for _, receipt := range receipts {
		state, guidance, needed := classifyDeliveryObservation(receipt)
		out = append(out, ports.RemoteDeliveryReminder{
			TargetRef:         receipt.Ref,
			SourceCommit:      receipt.Source,
			ExecutionState:    executionState,
			ManualAcceptance:  manualAcceptance,
			State:             state,
			Guidance:          guidance,
			LatestObservation: receipt.Latest,
			LastVerified:      receipt.LastVerified,
			ReminderNeeded:    needed,
		})
	}
	return out
}

func classifyDeliveryObservation(receipt ports.RemoteDeliveryReceipt) (state string, guidance string, reminderNeeded bool) {
	obsState := ""
	if receipt.Latest != nil {
		obsState = receipt.Latest.State
	}
	switch obsState {
	case "":
		return "unobserved", "reconcile_target", true
	case "verified":
		return "verified", "verified", false
	case "not_contained":
		return "not_contained", "check_squash_or_rebase", true
	case "target_absent":
		return "target_absent", "check_target_branch", true
	case "remote_unavailable":
		return "remote_unavailable", "check_remote_access", true
	default:
		return "proof_unavailable", "inspect_delivery_proof", true
	}
}
