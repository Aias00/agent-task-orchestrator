package runtime

import (
	"context"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// This gate runs only for candidates that would otherwise enter verification.
// Never turn a request for input or a genuine worker blocker into an auto-retry.
func (r *execution) checkRepair(ctx context.Context, s *executionStages, w ports.WorkerResult) (stageOutcome, error) {
	items := r.priorReview.items
	if len(items) == 0 {
		return stageContinue, nil
	}
	root, err := os.OpenRoot(r.wt.Path)
	if err != nil {
		return stageFinished, err
	}
	defer root.Close()
	checks, problem := contract.RepairCoverage(items, w.RepairChecks, func(c ports.WorkerRepairCheck) bool {
		stat, err := root.Stat(c.Path)
		return err == nil && stat.Mode().IsRegular() && r.engine.Redact != nil &&
			r.engine.Redact(c.Observation) == c.Observation && r.engine.Redact(c.Path) == c.Path
	})
	receipt := map[string]any{
		"attempt": r.binding.Attempt, "dispatch_id": r.workerDispatch.ID, "previous_product_id": r.priorReview.product,
		"expected": len(items), "reported": len(checks), "complete": problem == "", "repair_checks": checks,
	}
	if problem != "" {
		receipt["reason"] = bounded(problem, 2000)
		return r.retryWorkerFailure(ctx, s, "Incomplete repair evidence. Fix remaining obligations and return all repair_checks for the current worktree.", bounded(problem, 2000), receipt)
	}
	if err := r.event(ctx, "worker_repair_coverage", receipt); err != nil {
		return stageFinished, err
	}
	r.priorReview.checks = checks
	return stageContinue, nil
}
