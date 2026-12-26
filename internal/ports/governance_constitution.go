package ports

import "time"

// GovernanceLayer separates non-relaxable constitutional red lines from
// delegable operational policies.
type GovernanceLayer string

const (
	GovernanceConstitutional GovernanceLayer = "constitutional"
	GovernanceOperational    GovernanceLayer = "operational"
)

// GovernancePolicyKey identifies a governed policy knob.
type GovernancePolicyKey string

const (
	// Non-relaxable constitutional red lines:
	RedLineCredentialsIsolation      GovernancePolicyKey = "credentials_isolation"
	RedLineNoUnapprovedExternalWrite GovernancePolicyKey = "no_unapproved_external_write"
	RedLineCheckFilesIntegrity       GovernancePolicyKey = "check_files_integrity"
	RedLineNoIrreversibleDelete      GovernancePolicyKey = "no_irreversible_delete"
	RedLineHardCostCeiling           GovernancePolicyKey = "hard_cost_ceiling"

	// Delegable operational policy knobs:
	OpPolicyReviewRounds        GovernancePolicyKey = "review_rounds"
	OpPolicyRiskThreshold       GovernancePolicyKey = "risk_threshold"
	OpPolicyTemplateDefaults    GovernancePolicyKey = "template_defaults"
	OpPolicyNotificationCadence GovernancePolicyKey = "notification_cadence"
)

// GovernanceChangeRequest proposes modifying a policy setting.
type GovernanceChangeRequest struct {
	Actor       PrincipalID         `json:"actor"`
	Key         GovernancePolicyKey `json:"key"`
	Action      string              `json:"action"` // "relax" | "bypass" | "tighten" | "update"
	OldValue    string              `json:"old_value,omitempty"`
	NewValue    string              `json:"new_value"`
	Reason      string              `json:"reason"`
	RequestedAt time.Time           `json:"requested_at"`
}

// GovernanceAuditEntry is an immutable record written to the dedicated
// governance audit stream for both allowed operational updates and rejected
// constitutional violation attempts.
type GovernanceAuditEntry struct {
	EntryID     string              `json:"entry_id"`
	Layer       GovernanceLayer     `json:"layer"`
	Key         GovernancePolicyKey `json:"key"`
	Actor       PrincipalID         `json:"actor"`
	Action      string              `json:"action"`
	Allowed     bool                `json:"allowed"`
	OldValue    string              `json:"old_value,omitempty"`
	NewValue    string              `json:"new_value"`
	Reason      string              `json:"reason"`
	DecisionRef string              `json:"decision_ref"`
	Digest      SHA256              `json:"digest"`
	RecordedAt  time.Time           `json:"recorded_at"`
}
