package presentation

import (
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Only aggregate facts and frozen criterion identifiers can leave the node.
func publicConvergence(raw json.RawMessage) json.RawMessage {
	var s ports.WorkerConvergence
	if len(raw) > 2048 || json.Unmarshal(raw, &s) != nil || s.Observed.IsZero() || s.Changed != nil && s.Changed.After(s.Observed) ||
		min(s.Tests, s.Passed, s.Failed, s.Unchanged, s.Repeats) < 0 || s.Repeats > s.Passed ||
		!slices.Contains([]string{"unknown", "observing", "report_requested", "handoff_requested", "takeover_requested", "waiting_test"}, s.Action) ||
		!slices.Contains([]string{"", "running", "passed", "failed", "unavailable", "stale", "unknown"}, s.Preview) ||
		s.FailedCriterion != "" && (!contract.ValidToken(s.FailedCriterion) || !PublicStatusText(s.FailedCriterion)) {
		return nil
	}
	data, _ := json.Marshal(s)
	return data
}
