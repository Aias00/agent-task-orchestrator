package application

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/runtime"
)

func (a *ParentCommands) Land(context.Context, ports.Caller, ports.LandRequest) (ports.ControlReceipt, error) {
	return ports.ControlReceipt{}, api(ports.ErrParentTaskControl)
}

func (a *Local) Land(ctx context.Context, c ports.Caller, q ports.LandRequest) (ports.ControlReceipt, error) {
	t, other, err := a.selectTask(ctx, c, ports.OpLand, targetOf(q.TaskID))
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if other != nil {
		return other.Land(ctx, c, q)
	}
	return maintenanceEffect(ctx, a, c, ports.OpLand, q.Key, t, map[string]any{"push": q.Push}, func(ctx context.Context) (ports.ControlReceipt, error) {
		return a.LandStandalone(ctx, t, q.Push, nil)
	})
}

func (a *Local) LandStandalone(ctx context.Context, t ports.TaskRecord, push bool, expectedRun *ports.RunID) (ports.ControlReceipt, error) {
	var empty ports.ControlReceipt
	products, ok := a.Products.(interface {
		LandCompleted(context.Context, ports.TaskRecord, bool, func(context.Context) error) (ports.LandingReceipt, error)
	})
	if !ok || a.Locks == nil {
		return empty, api(ports.ErrUnsupportedCapability)
	}
	id := t.Summary.Task.ID
	if t.Summary.Task.Kind != ports.StandaloneTask || t.Summary.State != "completed" || t.Summary.Blocker != nil || t.Summary.ForegroundClosure != nil || t.LegacyAdvisoryCompletion || t.Product == nil {
		return empty, api(ports.ErrChecksRequired)
	}
	path, err := atoruntime.WorktreeLockPath(a.StateRoot, id)
	if err != nil {
		return empty, err
	}
	lease, err := a.Locks.Acquire(ctx, path, true)
	if err != nil {
		return empty, err
	}
	defer lease.Release()
	check := func(ctx context.Context) error {
		row, err := a.Rows.Task(ctx, id)
		if err != nil {
			return err
		}
		if row.Stop {
			return api(ports.ErrStopped)
		}
		if row.Revision != t.Revision || !sameTask(row.Summary.Task, t.Summary.Task) || row.Product == nil || row.Product.ID != t.Product.ID {
			return api(ports.ErrBindingChanged)
		}
		return nil
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	active, err := a.Rows.ActiveRunID(ctx, id)
	if err != nil {
		return empty, err
	}
	if active == nil || expectedRun != nil && *active != *expectedRun {
		return empty, api(ports.ErrChecksRequired)
	}
	run, err := a.Rows.Run(ctx, *active)
	if err != nil {
		return empty, err
	}
	if run.Binding.Task.ID != id || run.State != ports.RunSettled || run.Child != nil || run.Outcome == nil || *run.Outcome != "completed" || run.Reason != nil || (*active != t.Product.Run.RunID && (t.HostGit == nil || t.HostGit.Candidate.Run.RunID != *active)) {
		return empty, api(ports.ErrChecksRequired)
	}
	result, err := products.LandCompleted(ctx, t, push, check)
	if err != nil {
		return empty, err
	}
	detail, err := json.Marshal(result)
	return ports.ControlReceipt{Task: t.Summary.Task, RunID: active, State: ports.EffectApplied, Detail: detail}, err
}
