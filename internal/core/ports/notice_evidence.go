package ports

// LandingBudgetExhausted is the public host diagnostic for the existing
// landing repair limit. The outcome and retry policy still use LANDING_REPAIR_BLOCKED.
const LandingBudgetExhausted = "landing repair budget exhausted"

// NoticeEvidence is the bounded, run-scoped part of a blocking settlement.
// Worker classifications are reports. Only the verifier supplies Checks.
// No excerpt, command, path, finding or proposed action belongs here.
type NoticeEvidence struct {
	Reason       ErrorCode    `json:"reason"`
	Worker       string       `json:"worker,omitempty"`
	Checks       string       `json:"checks,omitempty"`
	CheckAttempt Attempt      `json:"-"` // Successful verification, possibly before a publication retry.
	Policy       PolicyAction `json:"policy,omitempty"`
	ReviewBudget bool         `json:"review_budget,omitempty"`
	Landing      string       `json:"landing,omitempty"`
	Repeat       string       `json:"repeat,omitempty"`
	// Public checkpoint diagnostics and live decisions are derived at read
	// time. They must never be inherited from a previous settlement.
	Checkpoint string `json:"-"`
	Decision   string `json:"-"`
}
