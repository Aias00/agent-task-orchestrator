package task

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestStructuredClarificationValidationAndPreview(t *testing.T) {
	prompt := &ports.ClarificationPrompt{
		Version:        1,
		Mode:           ports.ClarificationMultiChoice,
		MissingInfo:    []string{"Select which review findings to turn into rework"},
		Impact:         "Only selected findings are added to rework input; unselected findings remain unresolved.",
		ConfirmedFacts: []string{"Host unit tests passed on commit abc123"},
		Options: []ports.ClarificationOption{
			{ID: "f1", Label: "Fix nil deref in parser", Impact: "Modifies internal/parser.go", EvidenceRef: "review-1#f1"},
			{ID: "f2", Label: "Tighten RBAC scope check", Impact: "Modifies internal/transport/auth", EvidenceRef: "review-1#f2"},
			{ID: "f3", Label: "Rename helper variable", Impact: "Advisory style nit", EvidenceRef: "review-1#f3"},
		},
		AllowFreeText:     true,
		RecommendedOption: "f1",
	}

	req := ports.AskRequest{
		TaskID:        "task-11111111111111111111111111111111",
		Kind:          "review_clarification",
		Question:      "Choose findings to include in rework.",
		Reason:        "REVIEW_CHANGES_REQUESTED",
		Clarification: prompt,
	}
	if err := ValidateQuestion(req); err != nil {
		t.Fatalf("ValidateQuestion failed: %v", err)
	}

	q := ports.Question{
		ID:            "request-11111111111111111111111111111111",
		TaskID:        req.TaskID,
		Kind:          req.Kind,
		Text:          req.Question,
		Occurrence:    &ports.DecisionOccurrence{ID: "occurrence-1111"},
		Clarification: prompt,
	}

	// Select 2 of 3 findings -> unselected 3rd finding must NOT be marked solved,
	// and product acceptance remains a separate action.
	preview, err := PreviewClarificationSelection(q, []string{"f1", "f2"}, "")
	if err != nil {
		t.Fatalf("PreviewClarificationSelection failed: %v", err)
	}
	if len(preview.SelectedOptions) != 2 || len(preview.UnselectedOptions) != 1 || preview.UnselectedOptions[0].ID != "f3" {
		t.Fatalf("unexpected selection preview: %+v", preview)
	}
	if preview.UnselectedMarkedSolved {
		t.Fatal("unselected findings must never be marked solved")
	}
	if !preview.RequiresSeparateAccept {
		t.Fatal("answering a clarification question must never silently sign off product acceptance")
	}
	if preview.OccurrenceID != "occurrence-1111" {
		t.Fatalf("occurrence_id = %q, want occurrence-1111", preview.OccurrenceID)
	}

	// Structured JSON answer, comma-separated answer, and free-text fallback all work.
	if err := ValidateClarificationAnswer(q, `{"selected":["f1","f2"],"note":"defer f3"}`); err != nil {
		t.Fatalf("JSON structured answer rejected: %v", err)
	}
	if err := ValidateClarificationAnswer(q, "f1, f2"); err != nil {
		t.Fatalf("comma-separated answer rejected: %v", err)
	}
	if err := ValidateClarificationAnswer(q, "Handle f1 only and pause"); err != nil {
		t.Fatalf("free-text fallback rejected when AllowFreeText=true: %v", err)
	}

	// Legacy plain text question remains 100% compatible.
	legacyQ := ports.Question{ID: q.ID, TaskID: q.TaskID, Kind: "clarification", Text: "Which branch?"}
	if err := ValidateClarificationAnswer(legacyQ, "Use release/v2.13"); err != nil {
		t.Fatalf("legacy text answer rejected: %v", err)
	}

	// Strict single_choice without free-text rejects unknown options.
	strictQ := ports.Question{
		ID: q.ID,
		Clarification: &ports.ClarificationPrompt{
			Version:       1,
			Mode:          ports.ClarificationSingleChoice,
			AllowFreeText: false,
			Options:       []ports.ClarificationOption{{ID: "a", Label: "Option A"}, {ID: "b", Label: "Option B"}},
		},
	}
	if err := ValidateClarificationAnswer(strictQ, "a"); err != nil {
		t.Fatalf("valid single_choice rejected: %v", err)
	}
	if err := ValidateClarificationAnswer(strictQ, "unknown"); err == nil {
		t.Fatal("expected unknown single_choice option to be rejected when AllowFreeText=false")
	}
}
