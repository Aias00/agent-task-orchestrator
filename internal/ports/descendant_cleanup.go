package ports

import (
	"context"
	"time"
)

const (
	MaxObservedDescendants     = 256
	DescendantObservationEvent = "run_descendants_observed"
)

// DescendantObservation is host-private evidence from the admitted run owner.
type DescendantObservation struct {
	Version    int               `json:"version"`
	Task       TaskID            `json:"task_id"`
	Parent     TaskID            `json:"parent_id"`
	Run        RunID             `json:"run_id"`
	Generation Generation        `json:"generation"`
	At         time.Time         `json:"sampled_at"`
	Partial    bool              `json:"partial"`
	Processes  []ProcessIdentity `json:"processes"`
}

type DescendantObservations interface {
	SaveDescendantObservation(context.Context, RunBinding, ProcessIdentity, string, DescendantObservation) error
	ReadDescendantObservation(context.Context, TaskID, RunID) (*DescendantObservation, error)
}

// DescendantCleanup exposes counts of exact identities without process metadata.
type DescendantCleanup struct {
	Run        RunID      `json:"run_id"`
	Generation Generation `json:"generation"`
	Coverage   string     `json:"coverage"`
	SampledAt  *time.Time `json:"sampled_at,omitempty"`
	Exited     int        `json:"exited"`
	Replaced   int        `json:"pid_reused"`
	Unverified int        `json:"unverified"`
}

func (c DescendantCleanup) IsSettled() bool {
	return c.Coverage == "binding_mismatch" || c.Coverage != "unavailable" && c.Unverified == 0
}
