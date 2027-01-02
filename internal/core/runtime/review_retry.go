package runtime

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (r *execution) reuseImplementation(ctx context.Context, s *executionStages) (bool, error) {
	retry, old := r.reviewRetry, r.task.Product
	r.reviewRetry = nil
	if retry == nil || r.prep.Kind != ports.RunResume || r.verificationOnly() || old == nil ||
		old.Run.Task.ID != r.binding.Task.ID || old.Base != r.task.Spec.Base || old.ID != retry.Product || old.Run.RunID != retry.Source ||
		r.task.Reviewer == nil || r.task.Reviewer.Digest != retry.Reviewer || retry.Spec != r.task.Spec.Digest ||
		!ports.Equal(old.InputRevision, &retry.Revision) || !ports.Equal(old.InputSHA256, &retry.Input) ||
		r.inputs.Revision != retry.Revision || r.inputs.Digest != retry.Input || retry.Previous != r.priorReview.product ||
		len(retry.Checks) != len(r.priorReview.items) || !contract.ValidProduct(retry.Product) {
		return false, nil
	}
	checks, problem := contract.RepairCoverage(r.priorReview.items, retry.Checks, func(c ports.WorkerRepairCheck) bool {
		return r.engine.Redact != nil && r.engine.Redact(c.Observation) == c.Observation && r.engine.Redact(c.Path) == c.Path
	})
	if problem != "" || r.engine.Proof == nil {
		return false, nil
	}
	call, cancel := short(ctx)
	receipts, err := r.engine.Proof.CurrentChecks(call, r.binding.Task.ID, &retry.Source)
	cancel()
	if err != nil || !r.retryChecksMatch(*old, receipts) {
		return false, err
	}
	call, cancel = short(ctx)
	current, err := r.engine.Products.Snapshot(call, r.wt)
	cancel()
	if err != nil {
		return false, err
	}
	if current.ID != retry.Product || current.Base != r.wt.Base || old.Base != current.Base {
		return false, nil
	}
	// The second observation in runVerifyStage closes the handoff race.
	s.blockedProduct = retry.Product
	r.priorReview.checks = checks
	r.reviewRetry = retry
	return true, r.event(ctx, "review_implementation_reused", map[string]any{"source_run": retry.Source, "product_id": retry.Product})
}

// The old checks bind the candidate to the exhausted review. They do not
// satisfy the new run: runVerifyStage still executes the entire check set.
func (r *execution) retryChecksMatch(old ports.Product, receipts []ports.CheckReceipt) bool {
	var ids []string
	var attempt ports.Attempt
	for _, criterion := range r.task.Spec.Contract.Acceptance {
		if criterion.Kind != ports.CommandCriterion {
			continue
		}
		if len(ids) >= len(receipts) {
			return false
		}
		row := receipts[len(ids)]
		p := row.Proof
		b := p.Binding
		if row.Superseded || row.State != "passed" || row.Criterion != criterion.ID || p.Source != ports.ProofHostCheck ||
			b.TaskID != r.binding.Task.ID || !ports.Equal(b.RunID, &old.Run.RunID) ||
			!ports.Equal(b.ProductID, &old.ID) || !ports.Equal(b.Base, &old.Base) ||
			!ports.Equal(b.Generation, r.prep.Task.Generation) || row.CheckFilesSHA256 != r.task.Spec.CheckFilesDigest() ||
			b.Input == nil || b.Input.Digest != r.inputs.Digest || b.Input.Revision != r.inputs.Revision ||
			b.Attempt == nil || *b.Attempt < 1 || attempt != 0 && *b.Attempt != attempt ||
			old.ProducingRun == old.Run.RunID && old.ProducingAttempt > 0 && *b.Attempt != old.ProducingAttempt ||
			p.Event == nil || p.Event.TaskID != b.TaskID || !ports.Equal(p.Event.RunID, b.RunID) {
			return false
		}
		attempt = *b.Attempt
		digest, err := contract.CheckEvidenceDigest(r.task.Spec, b, row)
		if err != nil || string(digest) != p.ReceiptID {
			return false
		}
		ids = append(ids, p.ReceiptID)
	}
	digest, err := contract.ProductChecksDigest(ids)
	return err == nil && len(ids) == len(receipts) && digest == old.ChecksSHA256
}
