package ports

import "time"

// AcceptanceTier defines the cost-ordered truth funnel stages.
type AcceptanceTier string

const (
	AcceptanceTierFast     AcceptanceTier = "fast"
	AcceptanceTierStandard AcceptanceTier = "standard"
	AcceptanceTierDeep     AcceptanceTier = "deep"
)

// TieredAcceptanceCheck represents one check result inside a tiered truth funnel.
type TieredAcceptanceCheck struct {
	ID      string         `json:"id"`
	Tier    AcceptanceTier `json:"tier"`
	Passed  bool           `json:"passed"`
	Summary string         `json:"summary,omitempty"`
}

// TruthFunnelResult reports short-circuited tiered evaluation outcomes.
type TruthFunnelResult struct {
	Passed             bool             `json:"passed"`
	ShortCircuited     bool             `json:"short_circuited"`
	StoppedAtTier      AcceptanceTier   `json:"stopped_at_tier,omitempty"`
	EvaluatedCheckIDs  []string         `json:"evaluated_check_ids"`
	SkippedCheckIDs    []string         `json:"skipped_check_ids,omitempty"`
	FailedCheckIDs     []string         `json:"failed_check_ids,omitempty"`
}

// EvidenceProvenance tags each review/verification source with its model family
// and data source so high-risk tasks can require non-homologous independence.
type EvidenceProvenance struct {
	ReceiptID   string `json:"receipt_id"`
	ModelFamily string `json:"model_family"` // e.g. "claude", "gpt", "gemini", "host_deterministic"
	DataSource  string `json:"data_source"`  // e.g. "unit_test", "canary_metrics", "independent_diff"
	Passed      bool   `json:"passed"`
}

// EvidenceIndependenceReport checks whether consensus comes from independent
// model families and data sources rather than homogeneous agreement.
type EvidenceIndependenceReport struct {
	RequireNonHomologous bool     `json:"require_non_homologous"`
	Independent          bool     `json:"independent"`
	DistinctModelFamilies []string `json:"distinct_model_families"`
	DistinctDataSources   []string `json:"distinct_data_sources"`
	FailureReason        string   `json:"failure_reason,omitempty"`
}

// ExternalOracleResult binds a read-only external reality signal (canary
// metrics, performance benchmark, or blind evaluation) to an immutable digest.
type ExternalOracleResult struct {
	OracleID       string    `json:"oracle_id"`
	Kind           string    `json:"kind"` // "canary_metrics" | "benchmark" | "blind_eval"
	ReadOnly       bool      `json:"read_only"`
	Passed         bool      `json:"passed"`
	MetricSummary  string    `json:"metric_summary"`
	EvidenceDigest SHA256    `json:"evidence_digest"`
	ObservedAt     time.Time `json:"observed_at"`
}
