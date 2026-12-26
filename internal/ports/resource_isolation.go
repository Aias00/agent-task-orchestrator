package ports

import "time"

// ResourceStage separates worker execution, reviewer turns, and host checks.
type ResourceStage string

const (
	ResourceStageWorker    ResourceStage = "worker"
	ResourceStageReviewer  ResourceStage = "reviewer"
	ResourceStageHostCheck ResourceStage = "host_check"
)

// ResourceTraceSpan captures one observed or synthetic dispatch interval for
// read-only observation and offline scheduling simulation.
type ResourceTraceSpan struct {
	TaskID        TaskID        `json:"task_id"`
	ProjectID     ProjectID     `json:"project_id,omitempty"` // empty for standalone tasks
	Repo          RepoAlias     `json:"repo,omitempty"`
	NodeID        NodeID        `json:"node_id"`
	Stage         ResourceStage `json:"stage"`
	EnqueuedAt    *time.Time    `json:"enqueued_at,omitempty"` // nil when queue event missing
	StartedAt     *time.Time    `json:"started_at,omitempty"`
	EndedAt       *time.Time    `json:"ended_at,omitempty"`
	UnknownPinned bool          `json:"unknown_pinned,omitempty"` // EXECUTION_UNKNOWN keeps slot reserved
}

// ResourceStageObservation summarizes queue and run durations per node/project
// and execution stage without inferring CPU or memory exhaustion.
type ResourceStageObservation struct {
	NodeID               NodeID        `json:"node_id,omitempty"`
	ProjectID            ProjectID     `json:"project_id,omitempty"`
	Stage                ResourceStage `json:"stage"`
	SampleCount          int           `json:"sample_count"`
	QueueWaitSeconds     *float64      `json:"queue_wait_seconds,omitempty"` // nil when all queue events missing
	QueueWaitUnknown     int           `json:"queue_wait_unknown"`
	RunSeconds           float64       `json:"run_seconds"`
	MissingRunBounds     int           `json:"missing_run_bounds"`
	PeakConcurrency      int           `json:"peak_concurrency"`
	UnknownReservedSlots int           `json:"unknown_reserved_slots"`
}

// ResourceObservationReport presents stage-separated utilization by node and
// project while keeping standalone tasks visible and missing queue events explicit.
type ResourceObservationReport struct {
	ByNodeStage                 []ResourceStageObservation `json:"by_node_stage,omitempty"`
	ByProjectStage              []ResourceStageObservation `json:"by_project_stage,omitempty"`
	StandaloneTasks             int                        `json:"standalone_tasks"`
	UnknownCapacityReservations int                        `json:"unknown_capacity_reservations"`
	MissingQueueEvents          int                        `json:"missing_queue_events"`
}

// ResourceWorkloadItem represents one unit of work in an offline scheduler
// simulation. Simulation never occupies real slots or alters live dispatch.
type ResourceWorkloadItem struct {
	ID             string        `json:"id"`
	ProjectID      ProjectID     `json:"project_id,omitempty"`
	NodeID         NodeID        `json:"node_id"`
	Stage          ResourceStage `json:"stage"`
	SubmitAtSec    float64       `json:"submit_at_sec"`
	DurationSec    float64       `json:"duration_sec"`
	HeavyCheck     bool          `json:"heavy_check,omitempty"`
	UnknownPinned  bool          `json:"unknown_pinned,omitempty"`
	ProviderTokens *int64        `json:"provider_tokens,omitempty"`
	EstimatedCost  *float64      `json:"estimated_cost,omitempty"`
}

// ResourceSimPolicy configures one candidate offline scheduling policy with
// strictly independent concurrency, provider-token, and cost checks.
type ResourceSimPolicy struct {
	Name              string            `json:"name"`
	NodeCapacity      int               `json:"node_capacity"`
	HeavyCheckLimit   int               `json:"heavy_check_limit,omitempty"`   // 0 = unlimited up to NodeCapacity
	ProjectShares     map[ProjectID]int `json:"project_shares,omitempty"`      // per-project concurrent cap
	AcceptanceReserve int               `json:"acceptance_reserve,omitempty"`  // reserved slots for host_check/reviewer
	MaxProviderTokens *int64            `json:"max_provider_tokens,omitempty"` // independent from host concurrency
	MaxEstimatedCost  *float64          `json:"max_estimated_cost,omitempty"`  // independent from host concurrency
}

// ResourceSimProjectStats reports per-project wait time, completions, and
// starvation visibility under one simulated policy.
type ResourceSimProjectStats struct {
	ProjectID      ProjectID `json:"project_id"`
	Completed      int       `json:"completed"`
	QuotaDeferred  int       `json:"quota_deferred"`
	BudgetBlocked  int       `json:"budget_blocked"`
	AvgWaitSeconds float64   `json:"avg_wait_seconds"`
	MaxWaitSeconds float64   `json:"max_wait_seconds"`
}

// ResourceSimSummary captures reproducible offline simulation metrics for one policy.
type ResourceSimSummary struct {
	PolicyName                string                    `json:"policy_name"`
	Completed                 int                       `json:"completed"`
	QuotaDeferred             int                       `json:"quota_deferred"`
	BudgetBlocked             int                       `json:"budget_blocked"`
	UnknownPinnedReserved     int                       `json:"unknown_pinned_reserved"`
	TotalMakespanSeconds      float64                   `json:"total_makespan_seconds"`
	IdleSlotSeconds           float64                   `json:"idle_slot_seconds"`
	ByProject                 []ResourceSimProjectStats `json:"by_project,omitempty"`
	ControlChannelsUnaffected bool                      `json:"control_channels_unaffected"` // STOP, evidence, reconciliation
}

// ResourceSimComparison compares baseline scheduling against a candidate policy
// on the exact same workload trace with zero live side effects.
type ResourceSimComparison struct {
	Baseline        ResourceSimSummary `json:"baseline"`
	Candidate       ResourceSimSummary `json:"candidate"`
	StarvationRisks []string           `json:"starvation_risks,omitempty"`
}
