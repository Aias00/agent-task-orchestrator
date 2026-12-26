package ports

// ClarificationMode controls how a human clarification question collects input
// while keeping plain text compatibility for older clients.
type ClarificationMode string

const (
	ClarificationText         ClarificationMode = "text"
	ClarificationSingleChoice ClarificationMode = "single_choice"
	ClarificationMultiChoice  ClarificationMode = "multi_choice"
)

// ClarificationOption represents one selectable answer item (such as a review
// finding or concrete option) with its expected impact and evidence pointer.
type ClarificationOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Impact      string `json:"impact,omitempty"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

// ClarificationPrompt attaches optional structured clarification metadata to a
// standard Question without breaking legacy text-only clients.
type ClarificationPrompt struct {
	Version           int                   `json:"version"`
	Mode              ClarificationMode     `json:"mode"`
	MissingInfo       []string              `json:"missing_info,omitempty"`
	Impact            string                `json:"impact,omitempty"`
	ConfirmedFacts    []string              `json:"confirmed_facts,omitempty"`
	Options           []ClarificationOption `json:"options,omitempty"`
	AllowFreeText     bool                  `json:"allow_free_text"`
	RecommendedOption string                `json:"recommended_option,omitempty"`
}

// ClarificationSelectionPreview shows the exact scope impact before submitting
// a structured clarification answer. Unselected items are explicitly retained
// as unresolved and answering never implicitly accepts a product.
type ClarificationSelectionPreview struct {
	QuestionID             RequestID             `json:"question_id"`
	OccurrenceID           string                `json:"occurrence_id,omitempty"`
	Mode                   ClarificationMode     `json:"mode"`
	SelectedOptions        []ClarificationOption `json:"selected_options,omitempty"`
	UnselectedOptions      []ClarificationOption `json:"unselected_options,omitempty"`
	FreeText               string                `json:"free_text,omitempty"`
	UnselectedMarkedSolved bool                  `json:"unselected_marked_solved"` // Always false.
	RequiresSeparateAccept bool                  `json:"requires_separate_accept"`
}

// ParentDecisionItem represents one actionable member decision (question or
// manual acceptance) visible under a parent task, always retaining its own
// independent occurrence_id.
type ParentDecisionItem struct {
	TaskID           TaskID     `json:"task_id"`
	ChildKey         string     `json:"child_key,omitempty"`
	CauseCode        string     `json:"cause_code"`
	Category         string     `json:"category,omitempty"`
	Kind             string     `json:"kind"` // "question" | "manual_acceptance" | "reconciliation"
	RequestID        RequestID  `json:"request_id,omitempty"`
	ProductID        ProductID  `json:"product_id,omitempty"`
	OccurrenceID     string     `json:"occurrence_id"`
	Summary          string     `json:"summary"`
	EvidencePath     string     `json:"evidence_path,omitempty"`
	AllowedOperation Operation  `json:"allowed_operation,omitempty"`
	ActionTaken      string     `json:"action_taken,omitempty"`
	ExecutionUnknown bool       `json:"execution_unknown,omitempty"`
}

// UnifiedExceptionGroup aggregates multiple visible member items that share the
// same root cause into one human-readable summary while preserving every
// distinct occurrence_id for independent per-item decisions.
type UnifiedExceptionGroup struct {
	CauseCode        string               `json:"cause_code"`
	Category         string               `json:"category,omitempty"`
	VisibleCount     int                  `json:"visible_count"`
	Summary          string               `json:"summary"`
	ActionsTaken     []string             `json:"actions_taken,omitempty"`
	EvidenceLinks    []string             `json:"evidence_links,omitempty"`
	Decisions        []ParentDecisionItem `json:"decisions"`
	ExecutionUnknown bool                 `json:"execution_unknown,omitempty"`
}

// UnifiedParentReport presents a recipient-filtered grouped summary with
// strictly independent per-item decision handles.
type UnifiedParentReport struct {
	ParentTaskID    TaskID                  `json:"parent_task_id"`
	Generation      *Generation             `json:"generation,omitempty"`
	VisibleItems    int                     `json:"visible_items"`
	Groups          []UnifiedExceptionGroup `json:"groups,omitempty"`
}

// RecipientReport represents one notification or summary delivery candidate
// evaluated for safe cross-channel deduplication.
type RecipientReport struct {
	EventKey     string      `json:"event_key"`
	TaskID       TaskID      `json:"task_id"`
	Generation   *Generation `json:"generation,omitempty"`
	Destination  string      `json:"destination"`
	CauseCode    string      `json:"cause_code"`
	OccurrenceID string      `json:"occurrence_id,omitempty"`
	Channel      string      `json:"channel"`
	Summary      string      `json:"summary"`
}
