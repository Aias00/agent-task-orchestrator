package ports

import (
	"context"
	"regexp"
	"time"
)

type NoticeKind string
type NoticeState string
type NoticeID string
type DSHSessionID string

var dshSessionID = regexp.MustCompile(`^session-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (id DSHSessionID) Valid() bool { return dshSessionID.MatchString(string(id)) }

const (
	NoticeProgress          NoticeKind = "progress"
	NoticeCompletion        NoticeKind = "completion"
	NoticeCompletionSummary NoticeKind = "completion_summary"
	NoticeStopped           NoticeKind = "stopped"
	NoticeFailure           NoticeKind = "failure"
	NoticeQuestion          NoticeKind = "question"
	NoticeWatchdog          NoticeKind = "watchdog"
	NoticeParent            NoticeKind = "parent_task_completion"
	NoticeParentBlocked     NoticeKind = "parent_task_blocked"
	NoticeParentInput       NoticeKind = "parent_task_waiting_input"
	NoticeParentUnknown     NoticeKind = "parent_task_execution_unknown"
	NoticeParentFollowUp    NoticeKind = "parent_task_follow_up"
	NoticeFollowUp          NoticeKind = "controller_follow_up"

	NoticePending     NoticeState = "pending"
	NoticeClaimed     NoticeState = "claimed"
	NoticeUnknown     NoticeState = "unknown"
	NoticeSent        NoticeState = "sent"
	NoticeMuted       NoticeState = "muted"
	NoticeCancelled   NoticeState = "cancelled"
	NoticeUnsupported NoticeState = "unsupported"
	NoticeUnqueued    NoticeState = "not_queued"
	NoticeAvailable   NoticeState = "available" // Durable, read-only controller inbox.
)

type ParentExceptionNotice struct {
	ID         NoticeID    `json:"id"`
	Kind       NoticeKind  `json:"kind"`
	State      NoticeState `json:"state"`
	Epoch      Epoch       `json:"control_epoch"`
	Member     string      `json:"child_key,omitempty"`
	MemberID   TaskID      `json:"child_task_id,omitempty"`
	Generation *Generation `json:"generation,omitempty"`
	RunID      *RunID      `json:"run_id,omitempty"`
	Current    bool        `json:"current"`
	Body       string      `json:"message,omitempty"`
	Repository Repository  `json:"-"`
}

type Notification struct {
	ID          NoticeID
	TaskID      TaskID
	Kind        NoticeKind
	RelatedKind NoticeKind `json:",omitempty"`
	DedupeKey   string
	Target      *string // Private native session. Never in public trace or diagnostics.
	Body        string  // Private.
	Origin      SubmissionOrigin
	Repository  Repository
	State       NoticeState
	ReceiptID   *string
	Reason      *ErrorCode
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Category    NoticeCategory `json:"-"` // Recorded in the local enqueue event when kind alone is ambiguous.
}

type NoticeCategory string

const (
	NoticeDecisionCategory     NoticeCategory = "decision"
	NoticeExceptionCategory    NoticeCategory = "exception"
	NoticeDeliveryCategory     NoticeCategory = "delivery"
	NoticeProgressCategory     NoticeCategory = "progress"
	NoticeUnclassifiedCategory NoticeCategory = "unclassified"
)

type NoticeStage string
type NoticeStep string
type NoticePush string

const (
	NoticeRunFinished  NoticeStage = "run_finished"
	NoticeMemberPassed NoticeStage = "member_passed"
	NoticeParentPassed NoticeStage = "parent_passed"

	NoticeStepPassed     NoticeStep = "passed"
	NoticeStepFailed     NoticeStep = "failed"
	NoticeStepPending    NoticeStep = "pending"
	NoticeStepUnverified NoticeStep = "unverified"

	NoticePushSent       NoticePush = "pushed"
	NoticePushObserved   NoticePush = "observed"
	NoticePushSkipped    NoticePush = "skipped"
	NoticePushUnverified NoticePush = "unverified"
)

type NoticeOutcome struct {
	Stage          NoticeStage `json:"stage"`
	Product        ProductID   `json:"product_id,omitempty"`
	Checks         NoticeStep  `json:"host_checks,omitempty"`
	CheckAttempt   Attempt     `json:"check_attempt,omitempty"`
	Review         NoticeStep  `json:"review,omitempty"`
	Manual         NoticeStep  `json:"manual_acceptance,omitempty"`
	ManualCount    int         `json:"manual_count,omitempty"`
	Commit         NoticeStep  `json:"commit,omitempty"`
	CommitID       GitOID      `json:"commit_id,omitempty"`
	Landed         NoticeStep  `json:"local_landing,omitempty"`
	LandingTarget  string      `json:"landing_target,omitempty"`
	LandingHead    GitOID      `json:"landing_head,omitempty"`
	LandingEvent   EventID     `json:"landing_event,omitempty"`
	Push           NoticePush  `json:"push,omitempty"`
	RemoteTargets  int         `json:"remote_targets,omitempty"`
	RemoteVerified int         `json:"remote_verified,omitempty"`
	RemoteMissing  int         `json:"remote_not_contained,omitempty"`
	RemoteAbsent   int         `json:"remote_target_absent,omitempty"`
	Update         EventID     `json:"update,omitempty"` // Latest material delivery observation for this product.
}

type NoticeClaim struct {
	Notice    Notification
	Token     string
	Binding   SHA256
	ExpiresAt time.Time

	// Observer policy rechecked immediately before Begin.
	ProgressModeSource string
	Mode               NotificationMode
	StallInterval      time.Duration
	ControllerWakeup   bool
}

type ParentNoticeWitness struct {
	ParentID TaskID
	FinalID  TaskID
	Commit   GitOID
	Target   string
	Epoch    Epoch
}

type NoticeAttempt struct {
	Notice    Notification
	AttemptID string
	Binding   SHA256
	StartedAt time.Time
}

type QueueReceipt struct {
	AttemptID string
	Binding   SHA256
	Target    string
	MessageID string
}

// Outbox handles push delivery on an execution host or parent authority. Begin commits unknown
// before the sender call, and Finish compares the full original binding.
// For a local parent completion, Begin with no witness only revalidates
// cancellation or releases the claim for a fresh observation.
type Outbox interface {
	Pending(context.Context) ([]Notification, error)
	Claim(context.Context, Notification) (*NoticeClaim, error)
	Begin(context.Context, NoticeClaim, *ParentNoticeWitness) (*NoticeAttempt, error)
	Finish(context.Context, NoticeAttempt, QueueReceipt) (bool, error)
	DisposeBeforeSend(context.Context, NoticeClaim, NoticeState, *ErrorCode) (bool, error)
	Enqueue(context.Context, Notification) error
}

// CompletionOutbox expires a bounded batch of one standalone origin
// destination's unsent completions and updates the summary atomically.
// With a claim, only that notice is checked, just before send intent.
type CompletionOutbox interface {
	ExpireCompletions(ctx context.Context, repo Repository, target string, cutoff time.Time, after NoticeID, claim *NoticeClaim, summarize bool, limit int) (CompletionSweep, error)
}

type CompletionSweep struct {
	Expired   []NoticeID
	Preserved []NoticeID // Completions still requiring manual action.
	Next      NoticeID   // Resume after this row before delivering the summary.
}

type NoticeSender interface {
	Send(context.Context, NoticeAttempt) (*QueueReceipt, error)
}

type NotificationPolicy struct {
	Mode             NotificationMode
	ModeSource       string
	ProgressInterval time.Duration
	StallInterval    time.Duration
	CompletionTTL    time.Duration
	Enabled          bool
	ControllerWakeup bool `json:"-"`
	Muted            []RepoKey
	Sender           CapabilityDiagnostic
}

const DefaultCompletionTTL = 24 * time.Hour

const CompletionExpired ErrorCode = "COMPLETION_NOTIFICATION_EXPIRED"

// QueueOccupied is a pre-send delay. The notification is still pending.
const QueueOccupied ErrorCode = "CODEX_QUEUE_OCCUPIED"

const (
	WatchdogStalled                    = "EXECUTION_STALLED"
	WatchdogUnhandledFailure           = "UNHANDLED_FAILURE"
	TaskFailureMuted         ErrorCode = "TASK_FAILURE_MUTED"
	NoticeFailureCoalesced   ErrorCode = "FAILURE_COALESCED"
)

// InterventionNotice binds delivery evidence to one current task occurrence.
// Destination is a display label. Native session IDs and receipt IDs stay private.
type InterventionNotice struct {
	ExecutionBinding
	Event      BoardNoticeKind        `json:"event"`
	Occurrence string                 `json:"occurrence,omitempty"`
	Reason     ErrorCode              `json:"reason,omitempty"`
	Deliveries []InterventionDelivery `json:"deliveries"`
	ObservedAt *time.Time             `json:"observed_at,omitempty"`
	ExpiresAt  *time.Time             `json:"expires_at,omitempty"`
	NextStep   string                 `json:"next_step,omitempty"`
}

type InterventionDelivery struct {
	Destination string      `json:"destination"`
	State       NoticeState `json:"state"`
	At          *time.Time  `json:"updated_at,omitempty"`
	Reason      ErrorCode   `json:"reason,omitempty"`
	RouteID     string      `json:"route_id,omitempty"`
}

type FollowThroughState string

const (
	FollowPending    FollowThroughState = "pending_confirmation"
	FollowClaimed    FollowThroughState = "claimed"
	FollowDiagnosing FollowThroughState = "diagnosing"
	FollowRecovering FollowThroughState = "recovering"
	FollowWaiting    FollowThroughState = "waiting_user"
	FollowResolved   FollowThroughState = "resolved"
	FollowSuperseded FollowThroughState = "superseded"
)

// NoticeFollowThrough projects handling evidence for one authority occurrence.
// Delivery remains independent of the controller's explicit acknowledgment.
type NoticeFollowThrough struct {
	ExecutionBinding
	ParentID      *TaskID                  `json:"parent_task_id,omitempty"`
	Epoch         *Epoch                   `json:"control_epoch,omitempty"`
	ID            string                   `json:"occurrence_id"`
	State         FollowThroughState       `json:"state"`
	Responsible   ExecutionResponsible     `json:"responsible"`
	Reason        ErrorCode                `json:"reason,omitempty"`
	Since         *time.Time               `json:"since,omitempty"`
	ReadAt        *time.Time               `json:"read_at,omitempty"`
	ClaimedAt     *time.Time               `json:"claimed_at,omitempty"`
	ProgressAt    *time.Time               `json:"progress_at,omitempty"`
	Delivery      *InterventionDelivery    `json:"delivery,omitempty"`
	Reminder      *InterventionDelivery    `json:"reminder,omitempty"`
	Recovery      *NoticeRecovery          `json:"recovery,omitempty"`
	Resolution    *ExecutionProductBinding `json:"resolution,omitempty"`
	WatchdogAlert string                   `json:"watchdog_alert_id,omitempty"`
	Current       bool                     `json:"current"`
	// Read-time evidence for filtering a lagging cluster checkpoint.
	AnsweredQuestions []RequestID `json:"-"`
}

type NoticeRecovery struct {
	State     string     `json:"state"`
	Reason    ErrorCode  `json:"reason,omitempty"`
	Failures  int        `json:"failures"`
	Limit     int        `json:"limit"`
	Remaining int        `json:"remaining_attempts"`
	Next      *time.Time `json:"next_retry_at,omitempty"`
	Event     EventID    `json:"dispatch_event_id,omitempty"`
}

type MemberNoticeRecovery struct {
	Run        RunID          `json:"run_id"`
	Generation Generation     `json:"generation"`
	Receipt    NoticeRecovery `json:"receipt"`
}

type FollowThroughAction string

const (
	FollowRead     FollowThroughAction = "read"
	FollowTakeover FollowThroughAction = "claim"
	FollowDiagnose FollowThroughAction = "diagnose"
)

type FollowThroughReceipt struct {
	Action     FollowThroughAction
	Occurrence string
}

type WatchdogSample struct {
	Revision   Revision
	Task       TaskBinding
	Run        *RunBinding
	At         time.Time
	Interval   time.Duration
	Process    *ProcessObservation
	State      Observation
	ActivityAt *time.Time
	Product    *ProductID
	Detail     JSONDocument
}

type WatchdogAlert struct {
	NotificationState string
	NotificationError *ErrorCode
	FirstSeenAt       time.Time
	ResolvedAt        *time.Time
	ID                string
	TaskID            TaskID
	RunID             *RunID
	Kind              string
	State             string
	LastSeenAt        time.Time
	NoticeID          *NoticeID
	Detail            JSONDocument
}

type WatchdogTx interface {
	ReadWatchdog(context.Context, TaskID) (*WatchdogSample, []WatchdogAlert, error)
	SaveWatchdog(context.Context, WatchdogSample, []WatchdogAlert) error
}

type NotificationMode string

const (
	NotificationQuiet   NotificationMode = "quiet"
	NotificationNormal  NotificationMode = "normal"
	NotificationVerbose NotificationMode = "verbose"

	NotificationLegacyDefault = "legacy_default"

	NotificationModeSuppressed ErrorCode = "NOTIFICATION_MODE_SUPPRESSED"
)

func (p NotificationPolicy) ProgressEnabled() bool {
	return p.Enabled && p.Mode != NotificationQuiet && p.ProgressInterval > 0
}
