package application

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// PendingAcceptance verifies the checkout against the current standalone product.
func (a *Local) PendingAcceptance(ctx context.Context, caller ports.Caller, target ports.TaskTarget, view ports.StatusView) (*ports.PendingAcceptance, error) {
	if a == nil || a.NodeStore || a.Rows == nil || a.Products == nil || view.Run == nil ||
		view.Run.Stop || view.Run.State != ports.RunSettled || view.Task.State != "completed" {
		return nil, nil
	}
	if !slices.ContainsFunc(view.Criteria, func(c ports.CriterionEvidence) bool {
		return c.Criterion.Kind == ports.ManualCriterion && c.State != "passed"
	}) {
		return nil, nil
	}
	row, delegate, err := a.selectTask(ctx, caller, ports.OpAccept, target)
	if err != nil {
		return nil, err
	}
	b := row.Summary.Task
	if delegate != nil || b.ID != view.Task.Task.ID || b.Node != nil || b.Kind != ports.StandaloneTask ||
		row.Origin.Kind == "cluster_host_git" || row.Origin.Kind == "cluster" || row.Worktree == nil ||
		!task.ManualDecisionPending(row, view.Run.Binding.RunID) {
		return nil, nil
	}
	run, product := view.Run.Binding.RunID, row.Product.ID
	if !contract.ValidProduct(product) || !contract.ValidID(string(run), "run") || !task.StandaloneDecisionRunMatches(row, run) ||
		row.Product.Run.RunID != run && (view.Run.Kind != ports.RunHostGit || view.AcceptanceOccurrence == nil) {
		return nil, nil
	}
	current, err := a.Products.Snapshot(ctx, runtime.Worktree(*row.Worktree))
	if err != nil || task.ValidateAcceptance(row, &current.ID, nil, nil, nil) != nil {
		return nil, nil
	}
	out := &ports.PendingAcceptance{Run: run, Product: product}
	if o := task.ProductDecision(row, &run); o != nil {
		out.Occurrence = o.ID
	}
	return out, nil
}
