package host

import (
	"context"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// Retry unacknowledged execution receipts before pinning a subsequent run.
// Only the launcher uses this wrapper. Executor reads may hold a journal tx.
type launchBudget struct {
	ports.BudgetAuthority
	journal *sqlite.Local
}

func (a launchBudget) ReadBudget(ctx context.Context, loc ports.ExecutionLocation) (ports.BudgetSnapshot, error) {
	runs, err := a.journal.PendingBudgetRuns(ctx, loc.Local)
	if err != nil {
		return ports.BudgetSnapshot{}, err
	}
	for _, r := range runs {
		if r.Head.Location.Site != loc.Site {
			return ports.BudgetSnapshot{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		if _, err = (runtime.ExecutionBudget{Run: r, Journal: a.journal, Ledger: a.BudgetAuthority}).Reconcile(ctx); err != nil {
			return ports.BudgetSnapshot{}, err
		}
	}
	return a.BudgetAuthority.ReadBudget(ctx, loc)
}

func (a launchBudget) CheckExecutionGrant(ctx context.Context, r ports.BudgetRun, s ports.BudgetStage, member string, config ports.SHA256) (task.ClusterDelivery, error) {
	checker, ok := a.BudgetAuthority.(runtime.ExecutionGrantChecker)
	if !ok {
		return task.ClusterDelivery{}, contract.Error(ports.ErrForbidden, nil)
	}
	return checker.CheckExecutionGrant(ctx, r, s, member, config)
}

func (s *Services) bindExecutionBudget(ledger ports.BudgetAuthority) {
	// Only the launcher replays the journal. The executor may already hold a transaction.
	s.Queries.executionLedger = ledger
	s.App.Launcher.(*runtime.Launcher).EffectAuthority = launchBudget{ledger, s.Local}
}

func (q *LocalQueries) clusterExecutionGrant(ctx context.Context, r ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) (out task.ClusterDelivery, err error) {
	loc := r.Head.Location
	forbidden := contract.Error(ports.ErrForbidden, nil)
	if !q.App.NodeStore || q.Store.TakeoverSite(loc.Site.Node) != loc.Site || q.App.Preflight == nil {
		return out, forbidden
	}
	engine, ok := q.App.Executor.(*runtime.Executor)
	if !ok {
		return out, forbidden
	}
	checker, ok := engine.ExecutionBudgetAuthority().(runtime.ExecutionGrantChecker)
	if !ok {
		return out, forbidden
	}
	ctx = WithoutExecutionReplicas(ctx)
	if err := q.App.ActionPolicy.Require(ports.PolicyTaskAdmission, &loc.Local); err != nil {
		return out, err
	}
	saved, err := q.Store.PreparedBudgetRun(ctx, loc.Local, r.Run)
	if err != nil {
		return out, err
	}
	if saved != r {
		return out, forbidden
	}
	row, err := q.Store.Task(ctx, loc.Local)
	if err != nil {
		return out, err
	}
	if row.Stop || row.Spec.Digest != r.Head.Contract || row.Summary.Task.ID != loc.Local {
		return out, forbidden
	}
	run, err := q.Store.Run(ctx, r.Run)
	if err != nil {
		return out, err
	}
	if run.Stop || run.State != ports.RunRunning || run.Binding.Task.ID != loc.Local || run.Binding.Owner != r.Owner || !ports.Equal(run.Binding.OwnerEpoch, &r.OwnerEpoch) {
		return out, forbidden
	}
	// A reviewer override can differ from the frozen spec's original
	// reviewer. Validate the effective configuration used for this call.
	if row.Reviewer != nil {
		row.Reviewer, err = contract.ReadFrozenReviewer(row.Reviewer.Document, row.Reviewer.Digest)
		if err != nil {
			return out, err
		}
		row.Spec.Reviewer = row.Reviewer
	}
	if err = q.App.Preflight(ctx, row.Spec); err != nil {
		return out, err
	}
	role := "author"
	if stage == ports.BudgetReviewCall {
		role = "reviewer"
		config, err = successorReviewDigest(row.Reviewer, member, config)
		if err != nil {
			return out, err
		}
	} else if stage != ports.BudgetWorker || member != "" || config != row.Spec.Digest {
		return out, forbidden
	}
	delivery, err := checker.CheckExecutionGrant(ctx, r, stage, member, config)
	if err != nil {
		return out, err
	}
	if len(delivery.Selections) > 0 && (delivery.Grant.Role != role || delivery.Grant.Config != config || delivery.Grant.Member != member || delivery.Grant.Site != loc.Site || delivery.Grant.Repository != row.Spec.Repo.Key) {
		return out, forbidden
	}
	return delivery, nil
}

func (q *LocalQueries) RecheckClusterGrant(ctx context.Context, r ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) error {
	_, err := q.clusterExecutionGrant(ctx, r, stage, member, config)
	return err
}

func (q *LocalQueries) clusterMaterial(ctx context.Context, r ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) ([]task.AttachmentItem, error) {
	delivery, err := q.clusterExecutionGrant(ctx, r, stage, member, config)
	if err != nil || len(delivery.Selections) == 0 {
		return nil, err
	}
	return q.clusterSuccessorLeaves(ctx, r, delivery)
}

// ReconcileNodeBudgets delivers receipts left by a process that exited after
// committing its local journal. An active executor exclusively owns its queue.
// This operation never claims a dispatch and never starts a run.
func (s *Services) ReconcileNodeBudgets(ctx context.Context) error {
	if s.Node == nil || s.Executor == nil {
		return nil
	}
	ledger := s.Executor.ExecutionBudgetAuthority()
	if ledger == nil {
		return nil
	}
	runs, err := s.Local.PendingBudgetRuns(ctx, "")
	if err != nil {
		return err
	}
	var result error
	for _, r := range runs {
		if err := ctx.Err(); err != nil {
			return errors.Join(result, err)
		}
		loc := r.Head.Location
		if loc.Site != s.Local.TakeoverSite(s.Node.Binding) {
			result = errors.Join(result, contract.Error(ports.ErrBindingChanged, nil))
			continue
		}
		// active_run_id can retain the most recently settled run.
		row, e := s.Local.RunForTask(ctx, loc.Local, r.Run)
		if e != nil {
			result = errors.Join(result, e)
			continue
		}
		if row.State != ports.RunSettled {
			continue
		}
		if _, e = (runtime.ExecutionBudget{Run: r, Ledger: ledger, Journal: s.Local}).Reconcile(ctx); e != nil {
			result = errors.Join(result, e)
		}
	}
	return result
}
