package ports

// LandingBudgetExhausted is the public host diagnostic for the existing
// landing repair limit. The outcome and retry policy still use LANDING_REPAIR_BLOCKED.
const LandingBudgetExhausted = "landing repair budget exhausted"

// NoticeEvidence is the bounded, run-scoped part of a blocking settlement.
// Worker classifications are reports. Only the verifier supplies Checks.
// No excerpt, command, path, finding or proposed action belongs here.
type NoticeEvidence struct {
	Reason          ErrorCode    `json:"reason"`
	Worker          string       `json:"worker,omitempty"`
	Checks          string       `json:"checks,omitempty"`
	CheckAttempt    Attempt      `json:"-"` // Successful verification, possibly before a publication retry.
	Policy          PolicyAction `json:"policy,omitempty"`
	ReadOnlyFailure string       `json:"read_only_failure,omitempty"`
	ReviewBudget    bool         `json:"review_budget,omitempty"`
	Landing         string       `json:"landing,omitempty"`
	Repeat          string       `json:"repeat,omitempty"`
	RetryExhausted  bool         `json:"retry_exhausted,omitempty"`
	// Public checkpoint diagnostics and live decisions are derived at read
	// time. They must never be inherited from a previous settlement.
	Checkpoint string `json:"-"`
	Decision   string `json:"-"`
}

// MemberNoticeCheck projects a host check receipt onto the current review.
// It cannot authorize acceptance.
type MemberNoticeCheck struct {
	Run        RunID       `json:"run_id"`
	Product    ProductID   `json:"product_id,omitempty"`
	Generation *Generation `json:"generation"`
	Attempt    Attempt     `json:"attempt"`
	Event      EventID     `json:"event_id"`
}

func (c MemberNoticeCheck) Binds(child ChildSnapshot) bool {
	return c.Run != "" && Equal(&c.Run, child.RunID) && Equal(c.Generation, &child.Generation) && c.Attempt > 0 && c.Event > 0
}
