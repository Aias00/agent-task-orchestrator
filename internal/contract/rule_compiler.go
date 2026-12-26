package contract

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// CompileDecisionToRule validates and normalizes a rule distilled from a human
// rejection or rework item following the deterministic priority hierarchy:
// mechanical_check > structural_constraint > system_policy > text_rule.
//
// Text rules require an explicit explanation of why higher enforcement levels
// cannot guard the defect, and rules fully guarded by a mechanical check are
// automatically thinned to a single-line pointer.
func CompileDecisionToRule(rule ports.CompiledRule) (ports.CompiledRule, error) {
	if strings.TrimSpace(rule.RuleID) == "" || strings.TrimSpace(rule.Title) == "" {
		return ports.CompiledRule{}, Error(ports.ErrUsage, nil)
	}
	out := rule
	switch rule.Level {
	case ports.RuleMechanicalCheck:
		if strings.TrimSpace(rule.EnforcerRef) == "" {
			return ports.CompiledRule{}, Error(ports.ErrUsage, nil)
		}
		// Once fully guarded by a mechanical check, thin any redundant prose to a one-line pointer.
		out.TextBody = fmt.Sprintf("Enforced by %s.", strings.TrimSpace(rule.EnforcerRef))
		out.ThinnedToPointer = true
	case ports.RuleStructuralConstraint, ports.RuleSystemPolicy:
		if strings.TrimSpace(rule.EnforcerRef) == "" {
			return ports.CompiledRule{}, Error(ports.ErrUsage, nil)
		}
	case ports.RuleTextGuidance:
		if strings.TrimSpace(rule.WhyNotHigherLevel) == "" || strings.TrimSpace(rule.TextBody) == "" {
			return ports.CompiledRule{}, Error(ports.ErrUsage, nil)
		}
	default:
		return ports.CompiledRule{}, Error(ports.ErrUsage, nil)
	}
	return out, nil
}

// EvaluateDebtRatchet checks the existing-violation debt ratchet:
//   - New code has ZERO tolerance (newCodeViolations must be 0).
//   - Existing debt may only stay flat or shrink (current <= baseline).
//   - When current < baseline, the ratchet tightens the baseline downward.
func EvaluateDebtRatchet(ruleID string, baseline, current, newCodeViolations int) ports.DebtRatchetCheck {
	res := ports.DebtRatchetCheck{
		RuleID:             ruleID,
		BaselineViolations: baseline,
		CurrentViolations:  current,
		NewCodeViolations:  newCodeViolations,
		UpdatedBaseline:    baseline,
		Passed:             true,
	}
	if newCodeViolations > 0 {
		res.Passed = false
		res.FailureReason = fmt.Sprintf("new code introduced %d violation(s) under zero-tolerance rule %s", newCodeViolations, ruleID)
		return res
	}
	if current > baseline {
		res.Passed = false
		res.FailureReason = fmt.Sprintf("existing debt grew from %d to %d under rule %s", baseline, current, ruleID)
		return res
	}
	if current < baseline {
		res.UpdatedBaseline = current
	}
	return res
}

// ProjectMultiModelRules renders one authoritative rule set into synchronized
// CLAUDE.md, CODEX.md, and GEMINI.md projections.
func ProjectMultiModelRules(rules []ports.CompiledRule) ports.MultiModelRuleProjection {
	render := func(target string) string {
		var lines []string
		for _, r := range rules {
			if len(r.TargetModels) > 0 && !slices.Contains(r.TargetModels, target) {
				continue
			}
			body := strings.TrimSpace(r.TextBody)
			if body == "" && r.EnforcerRef != "" {
				body = "Enforced by " + r.EnforcerRef
			}
			lines = append(lines, fmt.Sprintf("- [%s] %s: %s", r.RuleID, r.Title, body))
		}
		return strings.Join(lines, "\n")
	}
	return ports.MultiModelRuleProjection{
		ClaudeMD: render("claude"),
		CodexMD:  render("codex"),
		GeminiMD: render("gemini"),
	}
}

// EvaluateRuleHealth flags rules whose human override rate exceeds maxOverrideRate
// (once at least minHits observations exist) for revision or retirement.
func EvaluateRuleHealth(ruleID string, totalHits, humanOverrides, minHits int, maxOverrideRate float64) ports.RuleHealthReport {
	rate := 0.0
	if totalHits > 0 {
		rate = float64(humanOverrides) / float64(totalHits)
	}
	action := "keep"
	if totalHits >= max(1, minHits) && rate > maxOverrideRate {
		action = "review_or_retire"
	}
	return ports.RuleHealthReport{
		RuleID:         ruleID,
		TotalHits:      totalHits,
		HumanOverrides: humanOverrides,
		OverrideRate:   rate,
		Action:         action,
	}
}
