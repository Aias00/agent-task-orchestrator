package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// A status read never inspects the live tree or grants reuse. Only resume can
// establish format exhaustion and revalidate the complete frozen binding.
func foregroundHandoff(view ports.StatusView, fields, stage map[string]json.RawMessage) map[string]any {
	if view.Task.ForegroundClosure != nil || view.Task.State != "blocked" || view.Task.Blocker == nil ||
		!view.Execution.Current || !statusRunMatches(view) || view.Run.State != ports.RunSettled {
		return nil
	}
	run := view.Run.Binding.RunID
	if !contract.ValidID(string(run), "run") {
		return nil
	}
	reason := *view.Task.Blocker
	pending := stringField(fields["recovery"], "run_id") == string(run) || stringField(fields["execution_uncertainty"], "run_id") == string(run)
	if !pending && reason != "INVALID_PROTOCOL" && reason != "REVIEW_CHANGES_REQUESTED" && reason != ports.ErrExecutionUnknown {
		return nil
	}
	out := map[string]any{"source_run": run, "implementation_reuse": "unavailable", "reason": reason}
	if pending || reason == ports.ErrExecutionUnknown {
		out["reconciliation_required"] = true
		out["reason"] = "execution_unknown"
		if view.Run.Stop {
			out["reason"] = "stop_with_unsettled_dispatch"
		}
	}
	var product struct {
		ID     ports.ProductID `json:"product_id"`
		Run    ports.RunID     `json:"run_id"`
		Checks ports.SHA256    `json:"checks_sha256"`
		Input  struct {
			Revision *ports.Revision `json:"revision"`
			Digest   ports.SHA256    `json:"sha256"`
		} `json:"task_input"`
	}
	if json.Unmarshal(fields["product"], &product) != nil || product.Run != run || !contract.ValidProduct(product.ID) {
		return out
	}
	out["candidate_product_id"] = product.ID
	if out["reconciliation_required"] != nil {
		return out
	}
	if product.Input.Revision == nil || *product.Input.Revision != view.Execution.Inputs.Stored || !contract.ValidSHA(product.Input.Digest) {
		out["reason"] = "input_unbound_or_changed"
		return out
	}
	if reason == "REVIEW_CHANGES_REQUESTED" {
		if list := handoffFindings(view, fields, product.ID); list != nil {
			out["unresolved_review"] = list
		}
	}
	ids := make([]string, 0)
	for _, row := range view.Criteria {
		if row.Criterion.Kind != ports.CommandCriterion {
			continue
		}
		proof := row.Source
		if row.State != "passed" || proof == nil || proof.Source != ports.ProofHostCheck ||
			proof.Binding.TaskID != view.Task.Task.ID || !ports.Equal(proof.Binding.RunID, &run) ||
			!ports.Equal(proof.Binding.Generation, view.Task.Task.Generation) || !ports.Equal(proof.Binding.ProductID, &product.ID) ||
			proof.Binding.Input == nil || proof.Binding.Input.Revision != *product.Input.Revision || proof.Binding.Input.Digest != product.Input.Digest ||
			proof.Event == nil || proof.Event.TaskID != view.Task.Task.ID || !ports.Equal(proof.Event.RunID, &run) ||
			!contract.ValidSHA(ports.SHA256(proof.ReceiptID)) {
			out["reason"] = "checks_unbound_or_changed"
			return out
		}
		ids = append(ids, proof.ReceiptID)
	}
	digest, err := contract.ProductChecksDigest(ids)
	if err != nil || digest != product.Checks {
		out["reason"] = "checks_unbound_or_changed"
		return out
	}
	out["host_check_receipts"] = ids
	if reason == "INVALID_PROTOCOL" && stringValue(stage["stage_id"]) == "review" && !view.Run.Stop &&
		(view.Run.Kind == ports.RunInitial || view.Run.Kind == ports.RunResume) && (view.Run.Preparation == nil || !view.Run.Preparation.VerificationOnly) {
		out["implementation_reuse"] = "revalidate_on_resume"
		out["reason"] = "review_format_and_candidate_must_be_verified"
		out["requires_new_checks_and_review"] = true
	}
	return out
}

// Local status carries a reference to paged findings; never copy private
// findings, repair paths or an earlier product's review into the handoff.
func handoffFindings(view ports.StatusView, fields map[string]json.RawMessage, product ports.ProductID) map[string]any {
	run := view.Run.Binding.RunID
	for _, source := range []struct{ key, id string }{{"review_panel", "group_id"}, {"review", "review_id"}} {
		row := publicObject(fields[source.key])
		var id int64
		if string(row["current"]) == "true" && stringValue(row["verdict"]) == "request_changes" &&
			stringValue(row["run_id"]) == string(run) && stringValue(row["product_id"]) == string(product) &&
			json.Unmarshal(row[source.id], &id) == nil && id > 0 {
			return map[string]any{source.id: id, "section": "findings"}
		}
	}
	r := view.Review
	if r == nil || r.Binding.Run.Task.ID != view.Task.Task.ID || !ports.Equal(r.Binding.Run.Task.Generation, view.Task.Task.Generation) ||
		r.Binding.Run.RunID != run || r.Binding.Product != product || r.Result.Verdict == nil || r.Result.Verdict.Verdict != "request_changes" {
		return nil
	}
	var ids []string
	for _, finding := range r.Result.Verdict.Findings {
		if contract.IsBlockingFinding(finding) && contract.ValidToken(finding.ID) && PublicStatusText(finding.ID) {
			ids = append(ids, finding.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return map[string]any{"blocking_finding_ids": ids}
}
