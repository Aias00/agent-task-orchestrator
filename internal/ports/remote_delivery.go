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

type RemoteDeliveryJournal interface {
	// Passing an empty request records the intent. A nonempty request opens or
	// replays a reconciliation against an existing intent.
	OpenRemoteDelivery(context.Context, TaskID, RemoteDeliveryTarget, SHA256) (RemoteDeliveryReceipt, error)
	FinishRemoteDelivery(context.Context, RemoteDeliveryScope, SHA256, RemoteDeliveryObservation) (RemoteDeliveryReceipt, error)
	RemoteDeliveryReceipts(context.Context, TaskID) ([]RemoteDeliveryReceipt, error)
}

type RemoteDeliveryProbe func(context.Context, GitOID, string) RemoteDeliveryObservation
