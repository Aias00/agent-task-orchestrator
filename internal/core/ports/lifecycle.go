package ports

import (
	"context"
	"time"
)

// IngressAttempt contains only references and bounded classifications. Request
// content and credentials stay in the existing business interfaces.
type IngressAttempt struct {
	Cursor     int64       `json:"cursor"`
	ID         string      `json:"ingress_id"`
	Transport  string      `json:"transport"`
	Operation  Operation   `json:"operation"`
	Principal  PrincipalID `json:"principal,omitempty"`
	Authority  Authority   `json:"authority,omitempty"`
	Repository RepoAlias   `json:"repository,omitempty"`
	TaskID     TaskID      `json:"task_id,omitempty"`
	RunID      RunID       `json:"run_id,omitempty"`
	CommandID  CommandID   `json:"command_id,omitempty"`
	LogicalID  string      `json:"operation_id,omitempty"`
	Outcome    string      `json:"outcome"`
	Reason     ErrorCode   `json:"reason,omitempty"`
	Duplicate  bool        `json:"duplicate,omitempty"`
	Started    time.Time   `json:"started_at"`
	Finished   *time.Time  `json:"finished_at,omitempty"`
}

type IngressStore interface {
	StartIngress(context.Context, IngressAttempt) error
	FinishIngress(context.Context, IngressAttempt) error
	ReadIngress(context.Context, string) (IngressAttempt, error)
	TaskIngress(context.Context, []TaskID, PrincipalID, Authority, int64, int) ([]IngressAttempt, error)
}

type ingressContext struct{}

func WithIngress(ctx context.Context, a *IngressAttempt) context.Context {
	return context.WithValue(ctx, ingressContext{}, a)
}

func Ingress(ctx context.Context) *IngressAttempt {
	a, _ := ctx.Value(ingressContext{}).(*IngressAttempt)
	return a
}

func BindIngress(ctx context.Context, task TaskBinding, run *RunID, command *CommandID) {
	if a := Ingress(ctx); a != nil && task.ID != "" {
		a.TaskID = task.ID
		if task.Repository.Alias != "" {
			a.Repository = task.Repository.Alias
		}
		if run != nil {
			a.RunID = *run
		}
		if command != nil {
			a.CommandID = *command
		}
	}
}

type LifecycleRequest struct {
	TaskID TaskID
	RunID  *RunID
	Cursor int64
	Limit  int
	Source string
}

type LifecycleReader interface {
	Lifecycle(context.Context, Caller, LifecycleRequest) (LifecycleView, error)
	LifecycleTask(context.Context, Caller, RunID) (TaskID, error)
}

// LifecycleEntry is a sanitized projection of owner evidence.
type LifecycleEntry struct {
	Cursor    int64          `json:"cursor"`
	EventID   string         `json:"event_id"`
	TaskID    TaskID         `json:"task_id"`
	RunID     *RunID         `json:"run_id,omitempty"`
	CommandID CommandID      `json:"command_id,omitempty"`
	Kind      string         `json:"kind"`
	State     string         `json:"state,omitempty"`
	At        time.Time      `json:"at,omitzero"`
	Facts     map[string]any `json:"facts,omitempty"`
}

type LifecyclePage struct {
	Entries []LifecycleEntry `json:"entries"`
	Next    *int64           `json:"next_cursor,omitempty"`
}

type LifecycleMember struct {
	TaskID     TaskID     `json:"task_id"`
	Kind       TaskKind   `json:"kind"`
	State      string     `json:"state"`
	Generation Generation `json:"generation"`
	RunID      *RunID     `json:"run_id,omitempty"`
	NodeID     *NodeID    `json:"node_id,omitempty"`
}

type LifecycleView struct {
	TaskID          TaskID                   `json:"task_id"`
	ParentID        *TaskID                  `json:"parent_task_id,omitempty"`
	Kind            TaskKind                 `json:"kind"`
	Origin          string                   `json:"business_origin,omitempty"`
	State           string                   `json:"state"`
	Stop            *bool                    `json:"stop_requested,omitempty"`
	Epoch           *Epoch                   `json:"control_epoch,omitempty"`
	RunID           *RunID                   `json:"run_id,omitempty"`
	Members         []LifecycleMember        `json:"members,omitempty"`
	Sources         map[string]LifecyclePage `json:"sources"`
	Remote          []LifecycleStream        `json:"node_streams,omitempty"`
	RemoteNext      *int64                   `json:"node_streams_next_cursor,omitempty"`
	RuntimeEvidence string                   `json:"runtime_evidence,omitempty"`
	Ingress         []IngressAttempt         `json:"ingress,omitempty"`
	IngressNext     *int64                   `json:"ingress_next_cursor,omitempty"`
}

// LifecycleStream binds evidence to the exact execution placement. A cursor is
// advanced only after the collector has committed the complete delivered page.
type LifecycleStream struct {
	ID            int64       `json:"stream_id"`
	TaskID        TaskID      `json:"task_id"`
	ParentID      *TaskID     `json:"parent_task_id,omitempty"`
	LocalTask     TaskID      `json:"local_task_id"`
	Source        string      `json:"source"`
	Generation    Generation  `json:"generation"`
	Node          NodeBinding `json:"node"`
	Cursor        int64       `json:"acknowledged_cursor"`
	PollEpoch     int64       `json:"poll_epoch,omitempty"`
	PrunedThrough int64       `json:"pruned_through,omitempty"`
	State         string      `json:"state"`
	ObservedAt    *time.Time  `json:"observed_at,omitempty"`
}

type LifecycleNodePage struct {
	Unresolved bool
	LifecyclePage
	// Idle describes the node's observation at the time of the read.
	Idle    bool
	Present bool
}

type LifecycleNodeRequest struct {
	Stream LifecycleStream
	Limit  int
}

type lifecycleCommandContext struct{}

func WithLifecycleCommand(ctx context.Context, id CommandID) context.Context {
	return context.WithValue(ctx, lifecycleCommandContext{}, id)
}

func LifecycleCommand(ctx context.Context) CommandID {
	id, _ := ctx.Value(lifecycleCommandContext{}).(CommandID)
	return id
}

type workerPickupContext struct{}

func WithWorkerPickup(ctx context.Context, dispatch EventID) context.Context {
	return context.WithValue(ctx, workerPickupContext{}, dispatch)
}

func WorkerPickup(ctx context.Context) EventID {
	id, _ := ctx.Value(workerPickupContext{}).(EventID)
	return id
}

const ForegroundClosedEvent = "foreground_closed"

// ForegroundDelivery is the local operator's declaration about a separate delivery.
type ForegroundDelivery struct {
	Operator       string `json:"operator"`
	DeliveryRepo   string `json:"delivery_repo"`
	DeliveryCommit GitOID `json:"delivery_commit"`
	StaticReview   string `json:"static_review"`
	ProductTests   string `json:"product_tests"`
}

// ForegroundClosure binds that declaration to the stopped run observed by ATO.
type ForegroundClosure struct {
	Version         int         `json:"version"`
	ReceiptID       string      `json:"receipt_id"`
	Source          string      `json:"source"`
	Actor           PrincipalID `json:"actor"`
	TaskID          TaskID      `json:"task_id"`
	RunID           RunID       `json:"run_id"`
	RunOutcome      string      `json:"run_outcome"`
	InputRevision   Revision    `json:"input_revision,omitempty"`
	SpecDigest      SHA256      `json:"spec_sha256,omitempty"`
	ObservedProduct ProductID   `json:"observed_product_id,omitempty"`
	RecordedAt      float64     `json:"recorded_at"`
	ForegroundDelivery
}
