package ports

// ContextDeskItem is one input material submitted for active-context "desk
// organization" (short conclusions stay active; long raw text is archived).
type ContextDeskItem struct {
	RefID       string `json:"ref_id"`
	Kind        string `json:"kind"` // "receipt" | "artifact" | "child_summary" | "history"
	Summary     string `json:"summary"`
	RawContent  string `json:"raw_content"`
	Digest      SHA256 `json:"digest"`
	Version     int    `json:"version"`
}

// ArchivedDeskReference stays inside active context as a tiny pointer so long
// payloads do not crowd the model's working memory.
type ArchivedDeskReference struct {
	RefID      string `json:"ref_id"`
	Kind       string `json:"kind"`
	Summary    string `json:"summary"`
	Digest     SHA256 `json:"digest"`
	Version    int    `json:"version"`
	RawBytes   int    `json:"raw_bytes"`
	Archived   bool   `json:"archived"`
}

// ActiveContextDesk holds the compacted active window plus out-of-band archived
// records that can be expanded on demand only after re-checking authorization
// and version/digest.
type ActiveContextDesk struct {
	ThresholdBytes int                     `json:"threshold_bytes"`
	TotalRawBytes  int                     `json:"total_raw_bytes"`
	ActiveBytes    int                     `json:"active_bytes"`
	ArchivedCount  int                     `json:"archived_count"`
	ActiveItems    []ArchivedDeskReference `json:"active_items"`
	Archive        map[string]ContextDeskItem `json:"-"`
}

// ExceptionSignal represents one raw action item or parent exception candidate
// prior to root-cause clustering.
type ExceptionSignal struct {
	TaskID          TaskID    `json:"task_id"`
	ChildKey        string    `json:"child_key,omitempty"`
	OccurrenceID    string    `json:"occurrence_id"`
	ReasonCode      string    `json:"reason_code"`
	BlockerCategory string    `json:"blocker_category"`
	ScopeOrCriterion string   `json:"scope_or_criterion,omitempty"`
	Summary         string    `json:"summary"`
	EvidenceRef     string    `json:"evidence_ref,omitempty"`
}

// ExceptionCluster folds multiple same-root-cause exceptions into one
// governance card while preserving every individual occurrence_id for audited
// batch rework or stop-loss execution.
type ExceptionCluster struct {
	ClusterKey          string            `json:"cluster_key"`
	ReasonCode          string            `json:"reason_code"`
	BlockerCategory     string            `json:"blocker_category"`
	ScopeOrCriterion    string            `json:"scope_or_criterion,omitempty"`
	Count               int               `json:"count"`
	AffectedTasks       []TaskID          `json:"affected_tasks"`
	DistinctOccurrences []string          `json:"distinct_occurrences"`
	Summary             string            `json:"summary"`
	EvidenceRefs        []string          `json:"evidence_refs,omitempty"`
	Items               []ExceptionSignal `json:"items"`
}

// DecisionOptionSummary presents one plain-language choice and its consequence.
type DecisionOptionSummary struct {
	Option      string `json:"option"`
	Consequence string `json:"consequence"`
	Recommended bool   `json:"recommended,omitempty"`
}

// HumanResultSummary is the concise business-facing layer (safe for IM/Feishu).
type HumanResultSummary struct {
	WhatWasDone     string                  `json:"what_was_done"`
	VisibleChanges  []string                `json:"visible_changes,omitempty"`
	DecisionPrompt  string                  `json:"decision_prompt,omitempty"`
	DecisionOptions []DecisionOptionSummary `json:"decision_options,omitempty"`
	IMBrief         string                  `json:"im_brief"`
}

// EngineeringEvidenceLayer holds expandable low-level artifacts separate from
// the human-facing summary.
type EngineeringEvidenceLayer struct {
	Commit         *GitOID  `json:"commit,omitempty"`
	DiffRef        string   `json:"diff_ref,omitempty"`
	CheckReceipts  []string `json:"check_receipts,omitempty"`
	ReviewReceipts []string `json:"review_receipts,omitempty"`
	TraceRef       string   `json:"trace_ref,omitempty"`
}

// LayeredExecutionSummary pairs the concise human summary with expandable
// engineering evidence.
type LayeredExecutionSummary struct {
	Human       HumanResultSummary       `json:"human_summary"`
	Engineering EngineeringEvidenceLayer `json:"engineering_evidence"`
}
