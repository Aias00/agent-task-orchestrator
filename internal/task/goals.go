package task

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func ValidateGoalMappings(original, local []ports.Criterion, mappings []ports.TaskGoalMapping) error {
	originalKinds, localKinds := map[string]ports.Criterion{}, map[string]ports.CriterionKind{}
	for _, c := range original {
		originalKinds[c.ID] = c
	}
	for _, c := range local {
		localKinds[c.ID] = c.Kind
	}
	seen := map[string]bool{}
	for _, m := range mappings {
		rule := originalKinds[m.Original]
		if seen[m.Original] || rule.FinalOnly || rule.Kind == "" || rule.Kind != localKinds[m.Local] ||
			!contract.ValidToken(m.Original) || !contract.ValidToken(m.Local) {
			return contract.Error(ports.ErrUsage, nil)
		}
		seen[m.Original] = true
	}
	return nil
}

func GoalCoverageState(evidence []ports.TaskGoalEvidence) string {
	passed, failed := false, false
	for _, e := range evidence {
		if !e.Contribution {
			passed = passed || e.State == "passed"
			failed = failed || e.State == "failed"
		}
	}
	switch {
	case passed && failed:
		return "conflict"
	case failed:
		return "failed"
	case passed:
		return "covered"
	case slices.ContainsFunc(evidence, func(e ports.TaskGoalEvidence) bool { return e.Contribution && e.State == "passed" }):
		return "final_pending"
	default:
		return "uncovered"
	}
}
