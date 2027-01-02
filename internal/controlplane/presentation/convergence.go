package presentation

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func statusRunMatches(view ports.StatusView) bool {
	return view.Run != nil && view.Run.Binding.Task.ID == view.Task.Task.ID &&
		sameGeneration(view.Run.Binding.Task.Generation, view.Task.Task.Generation)
}

// A local run ledger can omit the attempt until settlement. In that case the
// run-bound stage is the current attempt witness.
func stageAttempt(run *ports.RunRecord, fields map[string]json.RawMessage) (ports.Attempt, bool) {
	if stringValue(fields["run_id"]) != string(run.Binding.RunID) {
		return 0, false
	}
	var turn ports.Attempt
	if fields["turn"] != nil && (json.Unmarshal(fields["turn"], &turn) != nil || turn < 0) {
		return 0, false
	}
	return turn, run.Binding.Attempt == 0 || turn == run.Binding.Attempt
}

// Only aggregate facts and frozen criterion identifiers can leave the node.
func publicConvergence(raw json.RawMessage, started *time.Time) (json.RawMessage, bool) {
	var s struct {
		ports.WorkerConvergence
		Recovered  *time.Time `json:"last_check_recovery,omitempty"`
		Prechecked *time.Time `json:"precheck_finished_at,omitempty"`
	}
	if len(raw) > 2048 || json.Unmarshal(raw, &s) != nil || s.Observed.IsZero() ||
		min(s.Tests, s.Passed, s.Failed, s.Unchanged, s.Repeats) < 0 || s.Repeats > s.Passed ||
		!slices.Contains([]string{"unknown", "observing", "report_requested", "handoff_requested", "takeover_requested", "waiting_test"}, s.Action) ||
		!slices.Contains([]string{"", "running", "passed", "failed", "unavailable", "stale", "unknown"}, s.Preview) ||
		s.FailedCriterion != "" && (!contract.ValidToken(s.FailedCriterion) || !PublicStatusText(s.FailedCriterion)) {
		return nil, false
	}
	if started != nil && s.Observed.Before(*started) ||
		s.Recovered != nil && (s.Passed <= s.Repeats || s.Failed == 0 || s.Action == "unknown") ||
		s.Prechecked != nil && s.Preview != "passed" && s.Preview != "failed" {
		return nil, false
	}
	for _, at := range []*time.Time{s.Changed, s.Recovered, s.Prechecked} {
		if at != nil && (at.IsZero() || at.After(s.Observed) || started != nil && at.Before(*started)) {
			return nil, false
		}
	}
	if s.Changed != nil && (s.Recovered != nil && s.Recovered.Before(*s.Changed) ||
		s.Prechecked != nil && s.Prechecked.Before(*s.Changed)) {
		return nil, false
	}
	data, _ := json.Marshal(s)
	advanced := s.Action != "unknown" && (s.Changed != nil && s.Changed.Equal(s.Observed) ||
		s.Recovered != nil && s.Recovered.Equal(s.Observed) ||
		s.Prechecked != nil && s.Prechecked.Equal(s.Observed) && s.Preview == "passed")
	return data, advanced
}
