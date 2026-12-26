package runtime

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestSelfDiagnosisRoutesDispositionsAndDeduplicatesFixDrafts(t *testing.T) {
	// 1. Recurring cross-task template/framework defect -> fix_draft_candidate.
	report, err := BuildDiagnosticReport([]ports.DiagnosticIncident{
		{TaskID: "task-1", ReasonCode: "INPUT_MISSING_ROUND1", Category: "framework_or_template", ContextSymptom: "rework_input_after_dispatch", ReceiptRef: "rcpt-1", EvidenceComplete: true},
		{TaskID: "task-2", ReasonCode: "INPUT_MISSING_ROUND1", Category: "framework_or_template", ContextSymptom: "rework_input_after_dispatch", ReceiptRef: "rcpt-2", EvidenceComplete: true},
	})
	if err != nil {
		t.Fatalf("BuildDiagnosticReport failed: %v", err)
	}
	if report.SuggestedDisposition != ports.DispositionFixDraftCandidate || len(report.AffectedTasks) != 2 {
		t.Fatalf("report = %+v", report)
	}

	draft, err := SynthesizeFixDraft(
		report,
		nil,
		"Submit rework input concurrently with parent rebuild.",
		"internal/parent/graph.go",
		[]string{"go test -race ./internal/parent/..."},
		"Revert parent rework transaction commit.",
	)
	if err != nil {
		t.Fatalf("SynthesizeFixDraft failed: %v", err)
	}
	if draft.CreatesProductionTask || draft.MutatesHistoricalAcceptance || draft.ExpandsTaskAuthorization || draft.RecursiveDispatchAllowed {
		t.Fatalf("fix draft violated safety boundaries: %+v", draft)
	}

	// Re-collecting the same fault must find and deduplicate against the existing draft.
	deduped, err := SynthesizeFixDraft(report, []ports.FixDraft{draft}, "repro", "scope", []string{"check"}, "rollback")
	if err != nil {
		t.Fatalf("deduped SynthesizeFixDraft failed: %v", err)
	}
	if deduped.DraftID != draft.DraftID || deduped.DeduplicatedFrom != draft.DraftID {
		t.Fatalf("expected deduplication against %s, got %+v", draft.DraftID, deduped)
	}

	// 2. Incomplete evidence stays in diagnosis and refuses fix draft synthesis.
	incomplete, err := BuildDiagnosticReport([]ports.DiagnosticIncident{
		{TaskID: "task-3", ReasonCode: "EXECUTION_UNKNOWN", Category: "external_unknown", EvidenceComplete: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if incomplete.SuggestedDisposition != ports.DispositionStayInDiagnosis || len(incomplete.MissingEvidence) != 1 {
		t.Fatalf("incomplete report = %+v", incomplete)
	}
	if _, err := SynthesizeFixDraft(incomplete, nil, "r", "s", []string{"c"}, "rb"); err == nil {
		t.Fatal("expected incomplete diagnosis to reject fix draft creation")
	}
}
