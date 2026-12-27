package ports

import (
	"context"
	"time"
)

const (
	RemoteDeliveryIntentEvent   = "remote_delivery_intent"
	RemoteDeliveryOpenedEvent   = "remote_delivery_reconcile_opened"
	RemoteDeliveryObservedEvent = "remote_delivery_observed"
)

// RemoteDeliveryTarget identifies a configured origin without retaining its URL.
type RemoteDeliveryTarget struct {
	Ref    string `json:"target_ref"`
	Origin SHA256 `json:"origin_sha256"`
}

type RemoteDeliveryScope struct {
	Task    TaskID    `json:"task_id"`
	Run     RunID     `json:"run_id"`
	Product ProductID `json:"product_id"`
	Source  GitOID    `json:"source_commit"`
	RemoteDeliveryTarget
}

type RemoteDeliveryObservation struct {
	State string    `json:"state"`
	Head  GitOID    `json:"remote_head,omitempty"`
	At    time.Time `json:"observed_at"`
}

type RemoteDeliveryReceipt struct {
	RemoteDeliveryScope
	State        string                     `json:"state"`
	Latest       *RemoteDeliveryObservation `json:"latest_observation,omitempty"`
	LastVerified *RemoteDeliveryObservation `json:"last_verified,omitempty"`
}

// RemoteDeliveryReminder summarizes stored target-branch delivery proof for a
// local standalone Git task with a declared delivery intent. It separates
// execution state, manual acceptance, and stored remote observations without
// performing network probes, pushes, or worktree cleanup.
type RemoteDeliveryReminder struct {
	TargetRef         string                     `json:"target_ref"`
	SourceCommit      GitOID                     `json:"source_commit"`
	ExecutionState    string                     `json:"execution_state"`
	ManualAcceptance  string                     `json:"manual_acceptance"`
	State             string                     `json:"state"`
	Guidance          string                     `json:"guidance"`
	LatestObservation *RemoteDeliveryObservation `json:"latest_observation,omitempty"`
	LastVerified      *RemoteDeliveryObservation `json:"last_verified,omitempty"`
	ReminderNeeded    bool                       `json:"reminder_needed"`
}

type RemoteDeliveryJournal interface {
	// Passing an empty request records the intent. A nonempty request opens or
	// replays a reconciliation against an existing intent.
	OpenRemoteDelivery(context.Context, TaskID, RemoteDeliveryTarget, SHA256) (RemoteDeliveryReceipt, error)
	FinishRemoteDelivery(context.Context, RemoteDeliveryScope, SHA256, RemoteDeliveryObservation) (RemoteDeliveryReceipt, error)
	RemoteDeliveryReceipts(context.Context, TaskID) ([]RemoteDeliveryReceipt, error)
}

type RemoteDeliveryProbe func(context.Context, GitOID, string) RemoteDeliveryObservation
