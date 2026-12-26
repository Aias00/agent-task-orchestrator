package ports

// ReplaySampleCategory classifies the four offline evaluation dataset buckets.
type ReplaySampleCategory string

const (
	ReplayFaultReproduction ReplaySampleCategory = "fault_reproduction"
	ReplayNormalControl     ReplaySampleCategory = "normal_control"
	ReplayRegressionCase    ReplaySampleCategory = "regression_case"
	ReplayHumanPinned       ReplaySampleCategory = "human_pinned"
)

// ReplayDatasetSplit separates tuning samples from final holdout evaluation.
type ReplayDatasetSplit string

const (
	ReplaySplitTuning  ReplayDatasetSplit = "tuning"
	ReplaySplitHoldout ReplayDatasetSplit = "holdout"
)

// ReplaySample stores one authorized, sanitized offline evaluation fixture.
type ReplaySample struct {
	SampleID          string               `json:"sample_id"`
	Category          ReplaySampleCategory `json:"category"`
	Split             ReplayDatasetSplit   `json:"split"`
	SanitizedSource   string               `json:"sanitized_source"`
	BaselineRef       string               `json:"baseline_ref"`
	TemplateVersion   string               `json:"template_version,omitempty"`
	MinimalInput      string               `json:"minimal_input"`
	ExpectedOutcome   string               `json:"expected_outcome"`
	VerificationBasis string               `json:"verification_basis"`
}

// ReplayOutcome records one policy/version evaluation result on a ReplaySample.
type ReplayOutcome struct {
	SampleID     string `json:"sample_id"`
	Passed       bool   `json:"passed"`
	Determined   bool   `json:"determined"`
	ActualDetail string `json:"actual_detail,omitempty"`
}

// ReplayCaseComparison reports per-sample delta between baseline and candidate.
type ReplayCaseComparison struct {
	SampleID        string               `json:"sample_id"`
	Category        ReplaySampleCategory `json:"category"`
	Split           ReplayDatasetSplit   `json:"split"`
	TemplateVersion string               `json:"template_version,omitempty"`
	Delta           string               `json:"delta"` // "improved" | "unchanged" | "regressed" | "undetermined"
}

// ReplayComparisonReport summarizes reproducible offline replay comparisons
// with zero production side effects.
type ReplayComparisonReport struct {
	DatasetVersion        string                 `json:"dataset_version"`
	Improved              int                    `json:"improved"`
	Unchanged             int                    `json:"unchanged"`
	Regressed             int                    `json:"regressed"`
	Undetermined          int                    `json:"undetermined"`
	Cases                 []ReplayCaseComparison `json:"cases"`
	ProductionSideEffects bool                   `json:"production_side_effects"` // Always false.
}

// InterventionBacktestEvent fixes event order, authorization, receipts, and
// visible evidence at decision time for deterministic intervention backtesting.
type InterventionBacktestEvent struct {
	EventID                string             `json:"event_id"`
	Sample                 InterventionSample `json:"sample"`
	Recipient              string             `json:"recipient"`
	Generation             Generation         `json:"generation"`
	RequiredHumanAlert     bool               `json:"required_human_alert"` // Baseline requires reaching human
	AlreadySignedOff       bool               `json:"already_signed_off,omitempty"`
	AuthorizationRevoked   bool               `json:"authorization_revoked,omitempty"`
	PriorDeliveryUnknown   bool               `json:"prior_delivery_unknown,omitempty"`
	DuplicateOfEventID     string             `json:"duplicate_of_event_id,omitempty"`
	UserFeedbackLabel      string             `json:"user_feedback_label,omitempty"` // Review tag only; never mutates prod rules
}

// InterventionBacktestDiff captures one divergence between baseline and candidate.
type InterventionBacktestDiff struct {
	EventID         string             `json:"event_id"`
	BaselineAction  InterventionAction `json:"baseline_action"`
	CandidateAction InterventionAction `json:"candidate_action"`
	Reason          string             `json:"reason"`
}

// InterventionBacktestReport summarizes candidate vs baseline intervention
// behavior and enforces the hard veto red line against missed human requests or
// unauthorized recipient expansion.
type InterventionBacktestReport struct {
	PolicyVersion          string                     `json:"policy_version"`
	TotalEvents            int                        `json:"total_events"`
	BaselineNotifications  int                        `json:"baseline_notifications"`
	CandidateNotifications int                        `json:"candidate_notifications"`
	MissedRequiredAlerts   int                        `json:"missed_required_alerts"`
	ExpandedRecipientScope int                        `json:"expanded_recipient_scope"`
	FalseWakeups           int                        `json:"false_wakeups"`
	DuplicateDeliveries    int                        `json:"duplicate_deliveries"`
	Vetoed                 bool                       `json:"vetoed"`
	VetoReasons            []string                   `json:"veto_reasons,omitempty"`
	Diffs                  []InterventionBacktestDiff `json:"diffs,omitempty"`
	ProductionRulesMutated bool                       `json:"production_rules_mutated"` // Always false.
}
