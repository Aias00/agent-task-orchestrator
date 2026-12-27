package ports

import "time"

// RunUsage is a read model for the frozen worker invocation. Missing
// measurements stay nil, including when an attempt was never measured.
type RunUsage struct {
	Run         RunID        `json:"run_id"`
	Provider    ProviderKind `json:"provider,omitempty"`
	Model       string       `json:"model,omitempty"`
	Kind        RunKind      `json:"kind"`
	State       string       `json:"state"`
	Failure     string       `json:"failure,omitempty"`
	Created     time.Time    `json:"created_at"`
	Settled     *time.Time   `json:"settled_at,omitempty"`
	Elapsed     *float64     `json:"elapsed_seconds"`
	Input       *int64       `json:"input_tokens"`
	Output      *int64       `json:"output_tokens"`
	CachedInput *int64       `json:"cache_read_tokens"`
	CacheWrite  *int64       `json:"cache_write_tokens"`
	Reasoning   *int64       `json:"reasoning_tokens"`
	Total       *int64       `json:"total_tokens"`
	NativeCost  *float64     `json:"native_cost"`
	Currency    string       `json:"currency,omitempty"`
	Incidents   int          `json:"incident_events"`
}

type RunUsagePage struct {
	Runs []RunUsage `json:"runs"`
	Next *int64     `json:"next_cursor"`
}

// ExecutionTimelineEvent carries identifiers and a timestamp from the
// authoritative event ledger. Provider text and raw event details stay there.
type ExecutionTimelineEvent struct {
	Cursor EventID   `json:"cursor"`
	Run    *RunID    `json:"run_id,omitempty"`
	Kind   string    `json:"kind"`
	At     time.Time `json:"at"`
}

type ExecutionTimelinePage struct {
	Events []ExecutionTimelineEvent `json:"events"`
	Next   *int64                   `json:"next_cursor"`
	More   bool                     `json:"has_more"`
}

// InsightPricing declares a versioned table of per-million reported input
// and output token prices. Both rates are explicit, including a zero rate.
type InsightPricing struct {
	Version string        `json:"version"`
	Rates   []InsightRate `json:"rates"`
}

type InsightRate struct {
	Provider ProviderKind `json:"provider"`
	Model    string       `json:"model"`
	Currency string       `json:"currency"`
	Input    *float64     `json:"input_per_million"`
	Output   *float64     `json:"output_per_million"`
}
