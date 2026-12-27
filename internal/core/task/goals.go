package task

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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

// BuildGoalAlignment separates unmet original requirements from unmapped review
// findings or local-only criteria without inventing implicit mappings.
func BuildGoalAlignment(criteria []ports.TaskGoalCriterion, candidateChildren map[string][]string, unmapped []ports.TaskGoalUnmappedItem) *ports.TaskGoalAlignment {
	gaps := []ports.TaskGoalAlignmentItem{}
	for _, c := range criteria {
		if c.State == "covered" {
			continue
		}
		item := ports.TaskGoalAlignmentItem{
			CriterionID: c.ID,
			Kind:        c.Kind,
			Description: c.Description,
			State:       c.State,
			Guidance:    "needs_evidence",
		}
		if len(candidateChildren[c.ID]) > 0 {
			kids := slices.Clone(candidateChildren[c.ID])
			slices.Sort(kids)
			item.CandidateChildren = slices.Compact(kids)
		}
		for i := len(c.Evidence) - 1; i >= 0; i-- {
			ev := c.Evidence[i]
			if ev.State == "failed" && ev.Receipt != "" {
				item.LatestReceiptID = ev.Receipt
				break
			}
		}
		switch c.State {
		case "failed", "conflict":
			item.Guidance = "targeted_rework"
		case "final_pending":
			item.Guidance = "await_final_acceptance"
		}
		gaps = append(gaps, item)
	}
	items := []ports.TaskGoalUnmappedItem{}
	for _, u := range unmapped {
		if u.Guidance == "" {
			u.Guidance = "operator_scope_check"
		}
		items = append(items, u)
	}
	return &ports.TaskGoalAlignment{
		OriginalGaps:  gaps,
		UnmappedItems: items,
	}
}
