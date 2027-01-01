package runtime

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (r *execution) reuseImplementation(ctx context.Context, s *executionStages) (bool, error) {
	retry, old := r.reviewRetry, r.task.Product
	r.reviewRetry = nil
	if retry == nil || r.prep.Kind != ports.RunResume || old == nil || old.ID != retry.Product || old.Run.RunID != retry.Source ||
		r.task.Reviewer == nil || r.task.Reviewer.Digest != retry.Reviewer || retry.Spec != r.task.Spec.Digest ||
		r.inputs.Revision != retry.Revision || r.inputs.Digest != retry.Input || retry.Previous != r.priorReview.product ||
		len(retry.Checks) != len(r.priorReview.items) || !contract.ValidProduct(retry.Product) {
		return false, nil
	}
	call, cancel := short(ctx)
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
	r.priorReview.checks = retry.Checks
	r.reviewRetry = retry
	return true, r.event(ctx, "review_implementation_reused", map[string]any{"source_run": retry.Source, "product_id": retry.Product})
}
