package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func BriefState(state string) string {
	switch state {
	case "created", "pending", "queued", "launching", "running", "implementing", "verifying", "checking", "reviewing",
		"waiting_dependencies", "waiting_input", "needs_input", "awaiting_acceptance", "awaiting_parent_receipt", "notifying",
		"blocked", "failed", "completed", "passed", "cancelled", "stopped", "stopping", "unknown", "dispatch_unknown",
		"invalidating", "invalidated", "resetting", "reconciling", "integration_conflict",
		"reserved", "retry_pending", "preparing", "integrating", "resuming", "stop_requested":
		return state
	default:
		return "unknown"
	}
}

// BoundTaskBrief trims whole rows against the wire budget, preserving every
// identifier and counting each authorized row left out of the result.
func BoundTaskBrief(brief ports.TaskBrief, limit int, expand bool) ports.TaskBrief {
	brief.Tasks = brief.Tasks[:min(len(brief.Tasks), limit)]
	budget := ports.TaskBriefBytes - 96 // reserve the CLI/HTTP response envelope
	if expand {
		budget = 16 << 10
	}
	for {
		brief.Omitted = brief.Considered - len(brief.Tasks)
		raw, _ := json.Marshal(brief)
		if len(raw) <= budget || len(brief.Tasks) == 0 {
			return brief
		}
		brief.Tasks = brief.Tasks[:len(brief.Tasks)-1]
	}
}
