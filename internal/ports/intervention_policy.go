package ports

// InterventionAction identifies the shadow policy's recommended handling for
// one chat turn or observer sampling point.
type InterventionAction string

const (
	InterventionReply           InterventionAction = "reply"
	InterventionNotify          InterventionAction = "notify"
	InterventionUpdateWorkbench InterventionAction = "update_workbench"
	InterventionNoReply         InterventionAction = "no_reply"
	InterventionQuiet           InterventionAction = "quiet"
)

// InterventionSample captures the deterministic evidence visible at the moment
// an intervention decision is evaluated. Shadow evaluation never mutates state
// or triggers outbound sends.
type InterventionSample struct {
	SourceRef                  string             `json:"source_ref"`
	Channel                    string             `json:"channel"`                     // "feishu_chat" | "observer_progress" | "observer_alert"
	NotificationMode           string             `json:"notification_mode,omitempty"` // "quiet" | "normal" | "verbose"
	TaskID                     *TaskID            `json:"task_id,omitempty"`
	Owner                      string             `json:"owner,omitempty"`
	Authorized                 bool               `json:"authorized"`
	ExplicitProgressQuery      bool               `json:"explicit_progress_query,omitempty"`
	FollowupOnBotLink          bool               `json:"followup_on_bot_link,omitempty"`
	HasVerifiableLinkOrRequest bool               `json:"has_verifiable_link_or_request,omitempty"`
	SameHostCheckRunning       bool               `json:"same_host_check_running,omitempty"`
	OnlyElapsedTimeChanged     bool               `json:"only_elapsed_time_changed,omitempty"`
	PeriodicVerboseDue         bool               `json:"periodic_verbose_due,omitempty"`
	FirstCheckFailed           bool               `json:"first_check_failed,omitempty"`
	ReworkActive               bool               `json:"rework_active,omitempty"`
	ExplicitBlocker            bool               `json:"explicit_blocker,omitempty"`
	HasOpenQuestion            bool               `json:"has_open_question,omitempty"`
	HasPendingManualAcceptance bool               `json:"has_pending_manual_acceptance,omitempty"`
	ConfirmedFailure           bool               `json:"confirmed_failure,omitempty"`
	ExecutionUnknown           bool               `json:"execution_unknown,omitempty"`
	BaselineAction             InterventionAction `json:"baseline_action,omitempty"`
}

// InterventionRelevance is step 1 of shadow evaluation: mapping a signal to a
// task and owner. Matching scope only indicates checking is warranted; it never
// authorizes dispatch, resume, approval, or sending messages.
type InterventionRelevance struct {
	MatchedTask      *TaskID `json:"matched_task,omitempty"`
	MatchedOwner     string  `json:"matched_owner,omitempty"`
	CheckWarranted   bool    `json:"check_warranted"`
	AuthorizesAction bool    `json:"authorizes_action"`
	Reason           string  `json:"reason"`
}

// InterventionFactCheck is step 2 of shadow evaluation: determining whether a
// new actionable fact exists beyond elapsed time or already-handled rework.
type InterventionFactCheck struct {
	HasNewFact bool   `json:"has_new_fact"`
	FactKind   string `json:"fact_kind"`
	Reason     string `json:"reason"`
}

// InterventionRecommendation is the complete output of one shadow policy
// evaluation, recording source reference, policy version, rule, and baseline
// comparison without executing any side effects.
type InterventionRecommendation struct {
	SourceRef      string                `json:"source_ref"`
	PolicyVersion  string                `json:"policy_version"`
	Relevance      InterventionRelevance `json:"relevance"`
	FactCheck      InterventionFactCheck `json:"fact_check"`
	Action         InterventionAction    `json:"action"`
	MatchedRule    string                `json:"matched_rule"`
	Reason         string                `json:"reason"`
	BaselineAction InterventionAction    `json:"baseline_action"`
}
