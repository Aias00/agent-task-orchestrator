package contract

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ClassifyGovernanceLayer maps every policy key into either the non-relaxable
// constitutional layer or the delegable operational layer.
func ClassifyGovernanceLayer(key ports.GovernancePolicyKey) (ports.GovernanceLayer, bool) {
	switch key {
	case ports.RedLineCredentialsIsolation,
		ports.RedLineNoUnapprovedExternalWrite,
		ports.RedLineCheckFilesIntegrity,
		ports.RedLineNoIrreversibleDelete,
		ports.RedLineHardCostCeiling:
		return ports.GovernanceConstitutional, true
	case ports.OpPolicyReviewRounds,
		ports.OpPolicyRiskThreshold,
		ports.OpPolicyTemplateDefaults,
		ports.OpPolicyNotificationCadence:
		return ports.GovernanceOperational, true
	default:
		return "", false
	}
}

// EvaluateGovernanceChange enforces the constitutional vs operational hard
// separation and always produces a deterministic GovernanceAuditEntry for the
// dedicated governance audit stream.
//
// Constitutional red lines can NEVER be relaxed or bypassed by any operational
// request (even tightening is audited). Delegable operational policies may be
// updated with an explicit reason and actor.
func EvaluateGovernanceChange(req ports.GovernanceChangeRequest) (ports.GovernanceAuditEntry, error) {
	layer, known := ClassifyGovernanceLayer(req.Key)
	if !known || strings.TrimSpace(string(req.Actor)) == "" || strings.TrimSpace(req.NewValue) == "" || strings.TrimSpace(req.Reason) == "" {
		return ports.GovernanceAuditEntry{}, Error(ports.ErrUsage, nil)
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "relax", "bypass", "tighten", "update":
	default:
		return ports.GovernanceAuditEntry{}, Error(ports.ErrUsage, nil)
	}

	allowed := true
	decisionRef := "operational_policy_updated"
	var returnErr error

	if layer == ports.GovernanceConstitutional {
		if action == "relax" || action == "bypass" || action == "update" {
			allowed = false
			decisionRef = "constitutional_redline_violation_rejected"
			returnErr = Error(ports.ErrForbidden, nil)
		} else {
			// Only strict tightening of a constitutional control is permitted and audited.
			decisionRef = "constitutional_redline_tightened"
		}
	}

	digest, err := Digest([]any{
		"gov-audit-v1",
		string(layer),
		string(req.Key),
		string(req.Actor),
		action,
		allowed,
		req.OldValue,
		req.NewValue,
		req.Reason,
		req.RequestedAt.UTC().UnixNano(),
	})
	if err != nil {
		return ports.GovernanceAuditEntry{}, err
	}
	entry := ports.GovernanceAuditEntry{
		EntryID:     "gov-" + string(digest)[:16],
		Layer:       layer,
		Key:         req.Key,
		Actor:       req.Actor,
		Action:      action,
		Allowed:     allowed,
		OldValue:    req.OldValue,
		NewValue:    req.NewValue,
		Reason:      strings.TrimSpace(req.Reason),
		DecisionRef: decisionRef,
		Digest:      digest,
		RecordedAt:  req.RequestedAt.UTC(),
	}
	return entry, returnErr
}
