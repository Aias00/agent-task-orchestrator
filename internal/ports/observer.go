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
	ID         NoticeID
	TaskID     TaskID
	Kind       NoticeKind
	DedupeKey  string
	Target     *string // Private native session. Never in public trace or diagnostics.
	Body       string  // Private.
	Origin     SubmissionOrigin
	Repository Repository
	State      NoticeState
	ReceiptID  *string
	Reason     *ErrorCode
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type NoticeClaim struct {
	Notice    Notification
	Token     string
	Binding   SHA256
	ExpiresAt time.Time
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

type ObserverControl interface {
	StartObserver(context.Context) (ObserverReport, error)
	StopObserver(context.Context) (ObserverReport, error)
	NotificationPolicy(context.Context, *RepoKey) (NotificationPolicy, error)
}

type NotificationMode string

const (
	NotificationQuiet   NotificationMode = "quiet"
	NotificationNormal  NotificationMode = "normal"
	NotificationVerbose NotificationMode = "verbose"

	NotificationModeSuppressed ErrorCode = "NOTIFICATION_MODE_SUPPRESSED"
)

func (p NotificationPolicy) ProgressEnabled() bool {
	return p.Enabled && p.Mode != NotificationQuiet && p.ProgressInterval > 0
}
