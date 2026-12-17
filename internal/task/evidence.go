package task

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// CriterionFacts includes the current product witnessed by the caller. A
// historical check can omit newer fields. Those omissions remain visible in
// its ProofRef and never provide authorization to reuse a check.
type CriterionFacts struct {
	TaskID           ports.TaskID
	RunID            *ports.RunID
	Attempt          *ports.Attempt
	ProductID        *ports.ProductID
	Base             ports.GitOID
	Inputs           *ports.InputSnapshot
	Generation       *ports.Generation
	Checks           []ports.CheckReceipt // Oldest to newest, selected for the requested task/run.
	CheckFilesSHA256 ports.SHA256
	Acceptance       *ports.ProofRef
	AcceptedIDs      []string
	Accepted         bool
	LegacyAdvisory   bool
}

func CriterionEvidence(criteria []ports.Criterion, f CriterionFacts) []ports.CriterionEvidence {
	checks := make(map[string]ports.CheckReceipt)
	for _, check := range f.Checks {
		checks[check.Criterion] = check
	}
	out := make([]ports.CriterionEvidence, 0, len(criteria))
	for _, criterion := range criteria {
		row := ports.CriterionEvidence{Criterion: criterion, State: "pending"}
		reason := "no_evidence"
		if check, ok := checks[criterion.ID]; criterion.Kind == ports.CommandCriterion && ok {
			proof := check.Proof
			row.Source = &proof
			reason = checkApplicability(check, f)
			if reason == "" && (check.State == "passed" || check.State == "failed") {
				row.State = check.State
			} else if reason == "" {
				reason = "no_evidence"
			}
		} else if criterion.Kind == ports.ManualCriterion && f.Acceptance != nil && f.Accepted && slices.Contains(f.AcceptedIDs, criterion.ID) {
			proof := *f.Acceptance
			row.Source = &proof
			reason = manualApplicability(proof, f)
			if reason == "" {
				row.State = "passed"
			}
		}
		if reason != "" {
			row.Reason = &reason
		}
		out = append(out, row)
	}
	return out
}

func checkApplicability(check ports.CheckReceipt, f CriterionFacts) string {
	p := check.Proof
	b := p.Binding
	switch {
	case p.Source != ports.ProofHostCheck || b.TaskID != f.TaskID:
		return "binding_mismatch"
	case f.CheckFilesSHA256 != "" && (check.CheckFilesSHA256 != f.CheckFilesSHA256 || check.Delegated != nil || p.Event == nil):
		return "check_files_binding_mismatch"
	case check.Superseded || !equalPtr(b.RunID, f.RunID) ||
		b.Attempt != nil && f.Attempt != nil && *b.Attempt < *f.Attempt:
		return "superseded_check"
	case b.Base == nil || *b.Base == "":
		return "unbound_receipt"
	case b.ProductID == nil || *b.ProductID == "":
		return "check_changed_snapshot"
	case !equalPtr(b.ProductID, f.ProductID) || *b.Base != f.Base:
		return "snapshot_mismatch"
	case b.Attempt != nil && f.Attempt != nil && *b.Attempt != *f.Attempt:
		return "attempt_mismatch"
	}
	return additionalApplicability(b, f)
}

func manualApplicability(proof ports.ProofRef, f CriterionFacts) string {
	b := proof.Binding
	switch {
	case proof.Source != ports.ProofHuman || b.TaskID != f.TaskID:
		return "binding_mismatch"
	case f.LegacyAdvisory || b.ProductID == nil || *b.ProductID == "" || b.Base == nil || *b.Base == "":
		return "unbound_receipt"
	case !equalPtr(b.ProductID, f.ProductID) || *b.Base != f.Base:
		return "snapshot_mismatch"
	case f.Generation != nil && !equalPtr(b.RunID, f.RunID):
		return "run_mismatch"
	}
	return additionalApplicability(b, f)
}

func additionalApplicability(b ports.ProofBinding, f CriterionFacts) string {
	if b.Generation != nil && !equalPtr(b.Generation, f.Generation) {
		return "generation_mismatch"
	}
	if b.Input != nil && (f.Inputs == nil || b.Input.Revision != f.Inputs.Revision || b.Input.Digest != f.Inputs.Digest) {
		return "input_snapshot_mismatch"
	}
	return ""
}

// ReviewEvidenceReason evaluates the baseline product/config/run gate and
// reports binding gaps for the read-only verification plan.
func ReviewEvidenceReason(receipt *ports.ReviewReceipt, f CriterionFacts, config ports.SHA256, completedRun, verifiedPublication bool) string {
	if receipt == nil {
		return "no_evidence"
	}
	b := receipt.Proof.Binding
	if receipt.Proof.Source != ports.ProofReviewer || b.TaskID != f.TaskID ||
		receipt.Binding.Run.Task.ID != f.TaskID || b.RunID == nil || *b.RunID != receipt.Binding.Run.RunID {
		return "binding_mismatch"
	}
	if f.ProductID == nil || receipt.Binding.Product != *f.ProductID || b.ProductID != nil && *b.ProductID != *f.ProductID ||
		b.Base != nil && *b.Base != f.Base {
		return "snapshot_mismatch"
	}
	if receipt.Binding.ConfigSHA != config || b.ConfigSHA != nil && *b.ConfigSHA != config {
		return "configuration_mismatch"
	}
	if reason := additionalApplicability(b, f); reason != "" {
		return reason
	}
	if !completedRun && !verifiedPublication {
		return "unsettled_run"
	}
	if receipt.Tripwire != nil && receipt.Tripwire.State != ports.ObservationWitnessed {
		return "read_only_unverified"
	}
	if !receipt.Result.OK || receipt.Result.Verdict == nil {
		return "review_unavailable"
	}
	switch receipt.Result.Verdict.Verdict {
	case "approve":
		return ""
	case "request_changes":
		return "review_changes_requested"
	default:
		return "review_blocked"
	}
}

func ValidateAcceptance(record ports.TaskRecord, current *ports.ProductID, existing *ports.ProofRef, previousAttachment, attachment *ports.SHA256) error {
	id := record.Summary.Task.ID
	product := record.Product
	if record.Summary.State != "completed" || product == nil || record.LegacyAdvisoryCompletion {
		return contract.Error(ports.ErrChecksRequired, nil)
	}
	if product.Base != record.Spec.Base || current == nil || product.ID != *current {
		return contract.Error(ports.ErrProductChanged, &id)
	}
	if existing != nil && equalPtr(existing.Binding.ProductID, current) &&
		(existing.Binding.Base == nil || *existing.Binding.Base == product.Base) &&
		attachment != nil && !equalPtr(previousAttachment, attachment) {
		return contract.Error(ports.ErrDecisionConflict, &id)
	}
	return nil
}

type GuardrailViolation struct {
	Rule   string
	Path   string
	Change string
}

func GuardrailViolations(guard ports.Guardrails, changes []ports.DiffFile) []GuardrailViolation {
	out := make([]GuardrailViolation, 0)
	names := map[string]string{"A": "added", "M": "modified", "D": "deleted"}
	for _, file := range changes {
		matches := func(prefix string) bool {
			return file.Path == prefix || strings.HasPrefix(file.Path, prefix+"/")
		}
		change := file.Status
		if name := names[change]; name != "" {
			change = name
		}
		if file.Status == "D" && slices.ContainsFunc(guard.ForbidDeletePaths, matches) {
			out = append(out, GuardrailViolation{"forbid_delete_paths", file.Path, change})
		}
		if slices.ContainsFunc(guard.ProtectedPaths, matches) {
			out = append(out, GuardrailViolation{"protected_paths", file.Path, change})
		}
		if len(out) >= 200 {
			return out[:200]
		}
	}
	return out
}

// ValidateHostCheckSet applies the host publication check gate to the exact
// frozen criteria, ordered persisted check rows, and selected attempt.
func ValidateHostCheckSet(criteria []ports.Criterion, set ports.CheckSet, facts CriterionFacts, product ports.Product) error {
	bad := contract.Error(ports.ErrInvalidEvidence, &facts.TaskID)
	if !set.Passed || set.Failure != nil || facts.Attempt == nil || facts.RunID == nil || facts.ProductID == nil ||
		product.ID != *facts.ProductID || product.Base != facts.Base ||
		product.Run.Task.ID != facts.TaskID || product.Run.RunID != *facts.RunID || product.Run.Attempt != *facts.Attempt {
		return bad
	}
	required := make(map[string]bool)
	for _, c := range criteria {
		if c.Kind == ports.CommandCriterion {
			required[c.ID] = true
		}
	}
	if len(set.Receipts) != len(required) {
		return bad
	}
	ids := make([]string, 0, len(set.Receipts))
	for _, c := range set.Receipts {
		if !required[c.Criterion] || c.State != "passed" || c.Proof.Binding.Attempt == nil ||
			*c.Proof.Binding.Attempt != *facts.Attempt || c.Proof.ReceiptID == "" || checkApplicability(c, facts) != "" {
			return bad
		}
		delete(required, c.Criterion)
		ids = append(ids, c.Proof.ReceiptID)
	}
	digest, err := contract.ProductChecksDigest(ids)
	if err != nil || digest != product.ChecksSHA256 {
		return bad
	}
	return nil
}

// StandaloneProductGate evaluates one settled product against the task
// authority's current checks, review and human decision projection.
func StandaloneProductGate(view ports.StatusView, run ports.RunID, product ports.ProductID) string {
	state := string(view.Task.State)
	if state != "completed" || view.Run == nil || view.Run.State != ports.RunSettled ||
		view.Run.Binding.RunID != run || view.Run.Stop || view.Execution.Explanation.State == "unknown" {
		return state
	}
	type review struct {
		Run      ports.RunID     `json:"run_id"`
		Product  ports.ProductID `json:"product_id"`
		Verdict  string          `json:"verdict"`
		Current  bool            `json:"current"`
		Complete bool            `json:"complete"`
	}
	var evidence struct {
		Product struct {
			Run ports.RunID     `json:"run_id"`
			ID  ports.ProductID `json:"product_id"`
		} `json:"product"`
		Legacy           bool   `json:"legacy_advisory_completion"`
		Stopped          bool   `json:"stop_requested"`
		ReviewerRequired bool   `json:"reviewer_configured"`
		Review           review `json:"review"`
		Panel            review `json:"review_panel"`
	}
	if json.Unmarshal(view.Document, &evidence) != nil || !contract.ValidProduct(product) || evidence.Legacy ||
		evidence.Stopped || evidence.Product.Run != run || evidence.Product.ID != product {
		return state
	}
	if evidence.ReviewerRequired {
		r := evidence.Review
		if evidence.Panel.Current {
			r = evidence.Panel
			if !r.Complete {
				return state
			}
		}
		if !r.Current || r.Run != run || r.Product != product || r.Verdict != "approve" {
			return state
		}
	}
	gate := "passed"
	for _, criterion := range view.Criteria {
		proof := criterion.Source
		bound := criterion.State == "passed" && proof != nil &&
			equalPtr(proof.Binding.RunID, &run) && equalPtr(proof.Binding.ProductID, &product)
		switch criterion.Criterion.Kind {
		case ports.CommandCriterion:
			if !bound || proof.Source != ports.ProofHostCheck {
				return state
			}
		case ports.ManualCriterion:
			if !bound || proof.Source != ports.ProofHuman {
				gate = "awaiting_acceptance"
			}
		default:
			return state
		}
	}
	return gate
}

func ValidStandaloneDecisionBinding(binding ports.AcceptanceBinding) bool {
	return contract.ValidProduct(binding.ProductID) && contract.ValidID(string(binding.RunID), "run") &&
		binding.Generation == 0 && binding.InputSHA256 == ""
}

func ValidateStandaloneDecision(row ports.TaskRecord, binding *ports.AcceptanceBinding) error {
	if binding == nil {
		return nil
	}
	id := row.Summary.Task.ID
	if !ValidStandaloneDecisionBinding(*binding) {
		return contract.Error(ports.ErrUsage, &id)
	}
	if row.Product == nil || row.Product.ID != binding.ProductID || row.Product.Run.RunID != binding.RunID {
		return contract.Error(ports.ErrProductChanged, &id)
	}
	return nil
}
