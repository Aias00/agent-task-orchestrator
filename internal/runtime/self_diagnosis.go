package runtime

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// BuildDiagnosticReport aggregates structured blocker incidents into an
// evidence-backed report without capturing chain-of-thought or full prompts.
func BuildDiagnosticReport(incidents []ports.DiagnosticIncident) (ports.DiagnosticReport, error) {
	if len(incidents) == 0 {
		return ports.DiagnosticReport{}, contract.Error(ports.ErrUsage, nil)
	}
	first := incidents[0]
	fpRaw, err := contract.Digest([]any{"diag-v1", first.ReasonCode, first.Category, first.FailedCriterion, first.ContextSymptom})
	if err != nil {
		return ports.DiagnosticReport{}, err
	}
	report := ports.DiagnosticReport{
		FaultFingerprint: string(fpRaw)[:16],
		OccurrenceCount:  len(incidents),
	}

	anyIncomplete := false
	for _, inc := range incidents {
		if !slices.Contains(report.AffectedTasks, inc.TaskID) {
			report.AffectedTasks = append(report.AffectedTasks, inc.TaskID)
		}
		if inc.ReceiptRef != "" && !slices.Contains(report.EvidenceRefs, inc.ReceiptRef) {
			report.EvidenceRefs = append(report.EvidenceRefs, inc.ReceiptRef)
		}
		if inc.ProductRef != "" && !slices.Contains(report.EvidenceRefs, inc.ProductRef) {
			report.EvidenceRefs = append(report.EvidenceRefs, inc.ProductRef)
		}
		if !inc.EvidenceComplete {
			anyIncomplete = true
			report.MissingEvidence = append(report.MissingEvidence,
				fmt.Sprintf("task %s lacks complete receipt/external observation evidence", inc.TaskID))
		}
	}
	slices.Sort(report.AffectedTasks)
	slices.Sort(report.EvidenceRefs)

	report.ConfirmedFacts = append(report.ConfirmedFacts,
		fmt.Sprintf("reason_code=%s observed across %d task(s)", first.ReasonCode, len(report.AffectedTasks)))
	if first.FailedCriterion != "" {
		report.ConfirmedFacts = append(report.ConfirmedFacts, "failed_criterion="+first.FailedCriterion)
	}
	if first.ContextSymptom != "" {
		report.ConfirmedFacts = append(report.ConfirmedFacts, "context_symptom="+first.ContextSymptom)
	}

	switch {
	case anyIncomplete || first.Category == "external_unknown":
		report.SuggestedDisposition = ports.DispositionStayInDiagnosis
		report.PossibleCauses = append(report.PossibleCauses, "insufficient evidence or unverified external side effect")
	case first.Category == "env_preflight":
		report.SuggestedDisposition = ports.DispositionPreflightCheck
		report.PossibleCauses = append(report.PossibleCauses, "node environment or required tool unavailable")
	case first.Category == "contract_defect":
		report.SuggestedDisposition = ports.DispositionTargetedReworkPreview
		report.PossibleCauses = append(report.PossibleCauses, "reproducible artifact defect within existing task contract")
	case first.Category == "framework_or_template" && len(report.AffectedTasks) >= 2:
		report.SuggestedDisposition = ports.DispositionFixDraftCandidate
		report.PossibleCauses = append(report.PossibleCauses, "recurring cross-task framework or template defect")
	default:
		report.SuggestedDisposition = ports.DispositionStayInDiagnosis
		report.PossibleCauses = append(report.PossibleCauses, "single occurrence requires operator verification before drafting a global fix")
	}
	return report, nil
}

// SynthesizeFixDraft produces a deduplicated, human-confirmable FixDraft from a
// DiagnosticReport. If an existing draft already tracks the same fault
// fingerprint, it reuses that draft rather than opening duplicate tickets.
// Never spawns production tasks, mutates historical acceptance, expands
// authorization, or allows recursive repair dispatch.
func SynthesizeFixDraft(
	report ports.DiagnosticReport,
	existingDrafts []ports.FixDraft,
	minimalRepro string,
	changeScope string,
	regressionChecks []string,
	rollbackPlan string,
) (ports.FixDraft, error) {
	if report.SuggestedDisposition != ports.DispositionFixDraftCandidate {
		return ports.FixDraft{}, contract.Error(ports.ErrUsage, nil)
	}
	for _, existing := range existingDrafts {
		if existing.FaultFingerprint == report.FaultFingerprint {
			deduped := existing
			deduped.DeduplicatedFrom = existing.DraftID
			deduped.CreatesProductionTask = false
			deduped.MutatesHistoricalAcceptance = false
			deduped.ExpandsTaskAuthorization = false
			deduped.RecursiveDispatchAllowed = false
			return deduped, nil
		}
	}
	if strings.TrimSpace(minimalRepro) == "" || strings.TrimSpace(changeScope) == "" || len(regressionChecks) == 0 || strings.TrimSpace(rollbackPlan) == "" {
		return ports.FixDraft{}, contract.Error(ports.ErrUsage, nil)
	}
	return ports.FixDraft{
		DraftID:                     "draft-" + report.FaultFingerprint,
		FaultFingerprint:            report.FaultFingerprint,
		State:                       "draft_pending_human_confirmation",
		MinimalRepro:                strings.TrimSpace(minimalRepro),
		ChangeScope:                 strings.TrimSpace(changeScope),
		RegressionChecks:            slices.Clone(regressionChecks),
		RollbackPlan:                strings.TrimSpace(rollbackPlan),
		CreatesProductionTask:       false,
		MutatesHistoricalAcceptance: false,
		ExpandsTaskAuthorization:    false,
		RecursiveDispatchAllowed:    false,
	}, nil
}
