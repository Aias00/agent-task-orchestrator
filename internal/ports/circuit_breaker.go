package ports

// BudgetEnvelope sets independent ceilings for a project or parent task.
type BudgetEnvelope struct {
	ScopeID          string   `json:"scope_id"` // project_id or parent_task_id
	MaxTotalTokens   *int64   `json:"max_total_tokens,omitempty"`
	MaxEstimatedCost *float64 `json:"max_estimated_cost,omitempty"`
	MaxTotalAttempts *int     `json:"max_total_attempts,omitempty"`
}

// BudgetConsumption holds measured deterministic usage within a BudgetEnvelope.
type BudgetConsumption struct {
	UsedTokens   int64   `json:"used_tokens"`
	UsedCost     float64 `json:"used_cost"`
	UsedAttempts int     `json:"used_attempts"`
}

// CircuitBreakerPolicy defines deterministic systemic-failure stop-loss rules
// directly reusing observer signals (zero AI watchdog model).
type CircuitBreakerPolicy struct {
	WindowSize           int     `json:"window_size"`            // sliding window of recent settled runs
	MinSamples           int     `json:"min_samples"`            // minimum settled runs before rate trips
	MaxFailureRate       float64 `json:"max_failure_rate"`       // e.g. 0.50 (50% failed in window)
	MaxConsecutiveFails  int     `json:"max_consecutive_fails"`  // e.g. 3 consecutive deterministic failures
	MaxNoProgressStreak  int     `json:"max_no_progress_streak"` // reuses observer no_progress_streak
	PauseOnDeadWorkers   int     `json:"pause_on_dead_workers"`  // dead worker process count threshold
}

// CircuitBreakerSignal captures deterministic observer signals for evaluation.
type CircuitBreakerSignal struct {
	RecentOutcomes      []string `json:"recent_outcomes"` // "passed" | "failed" | "unknown"
	NoProgressStreak    int      `json:"no_progress_streak"`
	DeadWorkerProcesses int      `json:"dead_worker_processes"`
	HumanResetApproved  bool     `json:"human_reset_approved,omitempty"`
}

// DispatchGateDecision is the deterministic outcome of budget + circuit-breaker
// evaluation. When Tripped is true, new dispatches pause for review (leaving
// excess agents intentionally idle) while STOP, evidence, and EXECUTION_UNKNOWN
// reconciliation remain completely unaffected.
type DispatchGateDecision struct {
	State                     string   `json:"state"` // "open" | "paused_for_review"
	AllowNewDispatches        bool     `json:"allow_new_dispatches"`
	KeepExcessAgentsIdle      bool     `json:"keep_excess_agents_idle"`
	TrippedReasons            []string `json:"tripped_reasons,omitempty"`
	WindowFailureRate         *float64 `json:"window_failure_rate,omitempty"`
	ConsecutiveFailures       int      `json:"consecutive_failures"`
	RequiresHumanReview       bool     `json:"requires_human_review"`
	StopAndReconcileUnaffected bool    `json:"stop_and_reconcile_unaffected"`
}
