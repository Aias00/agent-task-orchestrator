package ports

import "time"

// RunEvalInterval represents one paired start/end span used to compute both
// wall-clock elapsed time (union) and branch-cumulative time (sum).
type RunEvalInterval struct {
	Branch   string     `json:"branch"`
	Category string     `json:"category"` // "execution" | "host_check" | "review" | "human_wait"
	StartAt  *time.Time `json:"start_at,omitempty"`
	EndAt    *time.Time `json:"end_at,omitempty"`
}

// RunEvalTiming separates wall-clock elapsed time from branch-cumulative time
// and explicitly tracks intervals with missing bounds.
type RunEvalTiming struct {
	WallClockSeconds        float64            `json:"wall_clock_seconds"`
	BranchCumulativeSeconds float64            `json:"branch_cumulative_seconds"`
	ByCategorySeconds       map[string]float64 `json:"by_category_seconds"`
	MissingIntervals        int                `json:"missing_intervals"`
	PrimaryWaitCategory     string             `json:"primary_wait_category,omitempty"`
}

// RunEvalFirstPass reports first-pass host check outcomes while separating
// runs that never entered checks, had unknown outcomes, or were recheck-only.
type RunEvalFirstPass struct {
	EvaluatedRuns     int      `json:"evaluated_runs"`
	PassedFirstPass   int      `json:"passed_first_pass"`
	PassRate          *float64 `json:"pass_rate,omitempty"`
	NotEnteredChecks  int      `json:"not_entered_checks"`
	UnknownConclusion int      `json:"unknown_conclusion"`
	RecheckOnly       int      `json:"recheck_only"`
}

// RunEvalReworkProgress compares adjacent verification/review rounds so
// operators can see whether rework resolved blockers or possibly repeated them.
type RunEvalReworkProgress struct {
	Round                  int      `json:"round"`
	PreviousRound          int      `json:"previous_round,omitempty"`
	FailedCriteria         []string `json:"failed_criteria,omitempty"`
	ResolvedCriteria       []string `json:"resolved_criteria,omitempty"`
	NewCriteria            []string `json:"new_criteria,omitempty"`
	BlockingFindings       int      `json:"blocking_findings"`
	AdvisoryFindings       int      `json:"advisory_findings"`
	ResolvedBlockers       int      `json:"resolved_blockers"`
	PossibleRepeatBlockers []string `json:"possible_repeat_blockers,omitempty"`
	NewBlockers            []string `json:"new_blockers,omitempty"`
	ReceiptIDs             []string `json:"receipt_ids,omitempty"`
}

// RunEvalUsage separates context bytes, deduplicated tool calls, provider
// reported tokens, and cost estimates, keeping missing measurements nil.
type RunEvalUsage struct {
	ContextKnownBytes   *int     `json:"context_known_bytes,omitempty"`
	DedupedToolCalls    int      `json:"deduped_tool_calls"`
	ProviderTotalTokens *int64   `json:"provider_total_tokens,omitempty"`
	EstimatedCost       *float64 `json:"estimated_cost,omitempty"`
	Currency            string   `json:"currency,omitempty"`
	MissingUsageSamples int      `json:"missing_usage_samples"`
}

// RunEvalNotificationTimeline records observable timestamps across one
// notification lifecycle without inferring read time or operator duration.
type RunEvalNotificationTimeline struct {
	NoticeID       string     `json:"notice_id"`
	EventTime      *time.Time `json:"event_time,omitempty"`
	DecisionTime   *time.Time `json:"decision_time,omitempty"`
	SendIntentTime *time.Time `json:"send_intent_time,omitempty"`
	ChannelAckTime *time.Time `json:"channel_ack_time,omitempty"`
	State          string     `json:"state,omitempty"`
	DisposedReason string     `json:"disposed_reason,omitempty"`
}

// RunEvalInterventionLabel represents one human-labeled notification/reply
// sample for evaluating intervention precision and recall.
type RunEvalInterventionLabel struct {
	OccurrenceID     string `json:"occurrence_id"`
	Destination      string `json:"destination"`
	Expected         string `json:"expected"`          // "alert" | "quiet" | "" (unlabeled)
	Selected         bool   `json:"selected"`          // whether policy chose to notify/reply
	Delivered        bool   `json:"delivered"`         // whether channel confirmed send
	DeliveryFailed   bool   `json:"delivery_failed"`   // selected but delivery failed
	WrongReply       bool   `json:"wrong_reply"`       // reply content inaccurate
	DeliveryAttempts int    `json:"delivery_attempts"` // >1 for same (occurrence_id, destination) => duplicate
}

// RunEvalInterventionQuality summarizes labeled intervention outcomes while
// keeping unlabeled samples, delivery failures, and wrong replies distinct.
type RunEvalInterventionQuality struct {
	ShouldAlertTotal          int      `json:"should_alert_total"`
	MissedAlerts              int      `json:"missed_alerts"`
	MissedAlertRate           *float64 `json:"missed_alert_rate,omitempty"`
	ShouldQuietTotal          int      `json:"should_quiet_total"`
	FalseWakeups              int      `json:"false_wakeups"`
	FalseWakeupRate           *float64 `json:"false_wakeup_rate,omitempty"`
	SelectedButDeliveryFailed int      `json:"selected_but_delivery_failed"`
	DuplicateDeliveries       int      `json:"duplicate_deliveries"`
	WrongReplyContent         int      `json:"wrong_reply_content"`
	UnlabeledCount            int      `json:"unlabeled_count"`
}

// RunEvalReport is the read-only execution review and quality summary for a
// task/run. It never modifies task state, retry logic, or budgets.
type RunEvalReport struct {
	TaskID        TaskID                        `json:"task_id"`
	Generation    *Generation                   `json:"generation,omitempty"`
	RunID         *RunID                        `json:"run_id,omitempty"`
	Timing        RunEvalTiming                 `json:"timing"`
	FirstPass     RunEvalFirstPass              `json:"first_pass"`
	Rework        []RunEvalReworkProgress       `json:"rework,omitempty"`
	Usage         RunEvalUsage                  `json:"usage"`
	Notifications []RunEvalNotificationTimeline `json:"notifications,omitempty"`
}
