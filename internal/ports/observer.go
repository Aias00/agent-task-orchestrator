package ports

import (
	"context"
	"time"
)

type NoticeKind string
type NoticeState string
type NoticeID string

const (
	NoticeCompletion    NoticeKind = "completion"
	NoticeFailure       NoticeKind = "failure"
	NoticeQuestion      NoticeKind = "question"
	NoticeWatchdog      NoticeKind = "watchdog"
	NoticeParent        NoticeKind = "parent_task_completion"
	NoticeParentBlocked NoticeKind = "parent_task_blocked"
	NoticeParentInput   NoticeKind = "parent_task_waiting_input"

	NoticePending     NoticeState = "pending"
	NoticeClaimed     NoticeState = "claimed"
	NoticeUnknown     NoticeState = "unknown"
	NoticeSent        NoticeState = "sent"
	NoticeMuted       NoticeState = "muted"
	NoticeCancelled   NoticeState = "cancelled"
	NoticeUnsupported NoticeState = "unsupported"
)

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

// Outbox owns only execution-host SQLite delivery. Begin commits unknown
// before the sender call, and Finish compares the full original binding.
type Outbox interface {
	Pending(context.Context) ([]Notification, error)
	Claim(context.Context, Notification) (*NoticeClaim, error)
	Begin(context.Context, NoticeClaim, *ParentNoticeWitness) (*NoticeAttempt, error)
	Finish(context.Context, NoticeAttempt, QueueReceipt) (bool, error)
	DisposeBeforeSend(context.Context, NoticeClaim, NoticeState, *ErrorCode) (bool, error)
	Enqueue(context.Context, Notification) error
}

type NoticeSender interface {
	Send(context.Context, NoticeAttempt) (*QueueReceipt, error)
}

type NotificationPolicy struct {
	Enabled bool
	Muted   []RepoKey
	Sender  CapabilityDiagnostic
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
