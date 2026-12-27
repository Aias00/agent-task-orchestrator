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
