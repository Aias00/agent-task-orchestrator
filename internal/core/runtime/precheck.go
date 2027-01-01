package runtime

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type previewRunner interface {
	Precheck(context.Context, ports.RunBinding, string, ports.SHA256, ports.ExecHooks) (string, error)
}
type previewSource interface {
	PrecheckCopy(context.Context, ports.Worktree, ports.ProductID, string) (string, func(), error)
}

func (r *execution) previewAvailable() bool {
	_, checks := r.engine.Checks.(previewRunner)
	_, source := r.engine.Products.(previewSource)
	return checks && source && r.task.Spec.CheckFiles == nil && len(r.task.Spec.SharedEnvironmentLinks) == 0 &&
		r.engine.ActionPolicy.Decide(ports.PolicyHostCheck) == ports.PolicyAllow &&
		slices.ContainsFunc(r.task.Spec.Contract.Acceptance, func(c ports.Criterion) bool {
			return c.Precheck && !c.RequiresLoopback && c.Kind == ports.CommandCriterion
		})
}

func (r *execution) preview(ctx context.Context, id ports.ProductID) (string, string, error) {
	if !r.previewAvailable() {
		return "unavailable", "", nil
	}
	copyCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	p := ports.Product{ID: id, Base: r.wt.Base, Branch: r.wt.Ref}
	if violations, err := r.inspectProduct(copyCtx, p, false); err != nil || len(violations) > 0 {
		return "unavailable", "", nil
	}
	dir, cleanup, err := r.engine.Products.(previewSource).PrecheckCopy(copyCtx, r.wt, id, r.path)
	if err != nil {
		return "unavailable", "", nil
	}
	defer cleanup()
	check := func(ctx context.Context) error {
		if err := r.requireRunning(ctx); err != nil {
			return err
		}
		inputs, err := r.engine.Material.StoredInputs(ctx, r.binding.Task.ID)
		if err != nil {
			return err
		}
		if ports.Revision(len(inputs)) != r.inputs.Revision || !slices.EqualFunc(inputs, r.inputs.Records, func(a, b ports.InputRecord) bool { return a.ID == b.ID && a.Revision == b.Revision }) {
			return invalid(ports.ErrInputPending)
		}
		product, err := r.engine.Products.Snapshot(ctx, r.wt)
		if err != nil {
			return err
		}
		if product.ID != id || product.Base != r.wt.Base {
			return invalid(ports.ErrProductChanged)
		}
		return nil
	}
	if err := check(copyCtx); err != nil {
		return "stale", "", nil
	}
	hooks := ports.ExecHooks{Stop: r.stop, Reaped: func(ctx context.Context, child ports.ProcessIdentity, _ bool) {
		_ = r.event(ctx, "worker_precheck_reaped", map[string]any{"attempt": r.binding.Attempt, "product_id": id, "exited": child})
	}, Started: func(g ports.ProcessGroup) error {
		if g.Leader.PID < 1 || g.Leader.Birth == "" || g.Leader.PID != g.PGID {
			return invalid(ports.ErrBindingChanged)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return r.event(ctx, "worker_precheck_started", map[string]any{"attempt": r.binding.Attempt, "product_id": id, "process": g.Leader, "input_revision": r.inputs.Revision})
	}}
	failed, err := r.engine.Checks.(previewRunner).Precheck(ctx, r.binding, dir, r.task.Spec.Digest, hooks)
	if err != nil {
		if codeOf(err, "") == ports.ErrCleanupBlocked {
			return "unknown", "", err
		}
		return "unavailable", "", nil
	}
	if err := check(ctx); err != nil {
		return "stale", "", nil
	}
	if failed != "" {
		return "failed", failed, nil
	}
	return "passed", "", nil
}
