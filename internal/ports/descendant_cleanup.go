package ports

import (
	"context"
	"time"
)

const (
	MaxObservedDescendants      = 256
	DescendantObservationEvent  = "run_descendants_observed"
	DescendantLaunchGatePending = "launch_gate_pending"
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
	// Version 2 binds each observation to one gated child start. Processes
	// is still the run-wide list of known identities used by STOP.
	Start    EventID          `json:"start_event_id,omitempty"`
	Leader   *ProcessIdentity `json:"leader,omitempty"`
	Executor *ProcessIdentity `json:"executor,omitempty"`
	Gaps     []string         `json:"coverage_gaps,omitempty"`
	Reaped   bool             `json:"reaped,omitempty"`
	NoForks  bool             `json:"no_forks,omitempty"`
}

type DescendantStart struct {
	ID          EventID
	Fingerprint SHA256
	Scope       SHA256
}

type DescendantCloseout struct {
	ID      EventID
	Process RunProcessEvent
}

type DescendantHistory struct {
	Starts          []DescendantStart
	Observations    []DescendantObservation
	Invalid         bool
	ObservationIDs  []EventID
	Closeouts       []DescendantCloseout
	Owner           *ProcessIdentity
	Prepared        EventID
	Reserved        EventID
	Claimed         EventID
	Settled         EventID
	Outcome         string
	TerminalInvalid bool
}

// ParentDescendantEvidence explains cleanup eligibility without exposing PIDs.
type ParentDescendantEvidence struct {
	Run                RunID    `json:"run_id"`
	Coverage           string   `json:"coverage"`
	Gaps               []string `json:"coverage_gaps,omitempty"`
	Exited             int      `json:"exited"`
	Replaced           int      `json:"pid_reused"`
	Live               int      `json:"live"`
	Unverified         int      `json:"unverified"`
	ExecutorUnverified bool     `json:"executor_identity_unverified,omitempty"`
	Recheck            string   `json:"recheck,omitempty"`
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
