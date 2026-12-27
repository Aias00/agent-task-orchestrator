package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// VerificationRows projects UP-07A read-only criterion evidence for status/evidence sections.
func (p *Projector) VerificationRows(criteria []ports.CriterionEvidence) []map[string]any {
	out := make([]map[string]any, 0, len(criteria))
	for _, row := range criteria {
		item := map[string]any{
			"criterion_id": row.Criterion.ID,
			"kind":         string(row.Criterion.Kind),
			"description":  row.Criterion.Description,
			"state":        row.State,
		}
		if len(row.Provenance) > 0 {
			raw, _ := json.Marshal(row.Provenance)
			item["provenance"] = json.RawMessage(raw)
		}
		if row.Reason != nil {
			item["reason"] = *row.Reason
		} else {
			item["reason"] = nil
		}
		if row.Source != nil {
			item["evidence"] = proofRef(row.Source)
			item["eligibility"] = eligibilityForReason(row.Reason)
		} else {
			item["evidence"] = nil
			if row.Reason != nil {
				item["eligibility"] = "reference_only"
			}
		}
		out = append(out, item)
	}
	return out
}

// VerificationPlan emits UP-07A binding-oriented rows. Shadow mode records planned reuse
// without authorizing skipped execution; runtime still runs frozen checks.
func (p *Projector) VerificationPlan(criteria []ports.CriterionEvidence) map[string]any {
	rows := make([]map[string]any, 0, len(criteria))
	for _, row := range criteria {
		entry := map[string]any{
			"criterion_id": row.Criterion.ID,
			"kind":         string(row.Criterion.Kind),
			"state":        row.State,
		}
		mode := "execute"
		planned := "execute"
		eligibility := eligibilityForReason(row.Reason)
		if row.Source != nil {
			entry["source"] = proofRef(row.Source)
		}
		if row.Reason != nil {
			entry["reason"] = *row.Reason
		}
		if p.ShadowVerificationPlan {
			mode = "shadow"
			if eligibility == "" && row.State == "passed" {
				planned = "reuse_candidate"
				eligibility = "reference_only"
			}
		}
		entry["mode"] = mode
		entry["planned"] = planned
		if eligibility != "" {
			entry["eligibility"] = eligibility
		}
		rows = append(rows, entry)
	}
	return map[string]any{"version": schemaVersion, "items": rows}
}

func proofRef(ref *ports.ProofRef) map[string]any {
	if ref == nil {
		return nil
	}
	out := map[string]any{
		"source":     string(ref.Source),
		"receipt_id": ref.ReceiptID,
	}
	b := ref.Binding
	if b.RunID != nil {
		out["run_id"] = string(*b.RunID)
	}
	if b.Attempt != nil {
		out["attempt"] = int64(*b.Attempt)
	}
	if b.ProductID != nil {
		out["product_id"] = string(*b.ProductID)
	}
	if b.Base != nil {
		out["base_commit"] = string(*b.Base)
	}
	if ref.Event != nil && ref.Event.TaskID == b.TaskID {
		out["event_id"] = ref.Event.ID
	}
	if ref.RowID != nil {
		out["check_row_id"] = *ref.RowID
	}
	return out
}

func eligibilityForReason(reason *string) string {
	if reason == nil {
		return ""
	}
	switch *reason {
	case "":
		return ""
	case "missing_closed_inputs", "input_snapshot_mismatch", "unbound_receipt":
		return "reference_only"
	case "snapshot_mismatch", "superseded_check", "binding_mismatch", "attempt_mismatch", "generation_mismatch", "check_files_binding_mismatch":
		return "not_applicable"
	default:
		return "reference_only"
	}
}
