package application

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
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
	return maintenanceEffect(ctx, a, c, ports.OpLand, q.Key, t, q.Arguments(), func(ctx context.Context) (ports.ControlReceipt, error) {
		if t.Product == nil {
			return a.LandStandalone(ctx, t, q, nil)
		}
		purpose := string(t.Product.ID) + ":" + string(t.Spec.Digest)
		if q.Push {
			purpose += ":push"
		} else {
			purpose += ":local"
		}
		if q.ForceReview {
			purpose += ":force-review"
		}
		if t.HostGit != nil {
			purpose += ":" + string(t.HostGit.Candidate.Commit) + ":" + t.HostGit.Candidate.Ref
		}
		if err := a.requireActionPolicy(ctx, ports.PolicyGitPublication, t.Summary.Task.ID, purpose, &t.Product.Run.RunID); err != nil {
			return ports.ControlReceipt{}, err
		}
		return a.LandStandalone(ctx, t, q, nil)
	})
}

func (a *Local) LandStandalone(ctx context.Context, t ports.TaskRecord, q ports.LandRequest, expectedRun *ports.RunID) (ports.ControlReceipt, error) {
	var empty ports.ControlReceipt
	products, ok := a.Products.(interface {
		LandProduct(context.Context, ports.TaskRecord, ports.LandRequest, func(context.Context) error) (ports.LandingReceipt, error)
	})
	if !ok || a.Locks == nil {
		return empty, api(ports.ErrUnsupportedCapability)
	}
	id := t.Summary.Task.ID
	override := q.ForceReview && (t.Summary.State == "stopped" || t.Summary.State == "blocked")
	if t.Summary.Task.Kind != ports.StandaloneTask || t.Summary.ForegroundClosure != nil || t.Product == nil {
		return empty, api(ports.ErrChecksRequired)
	}
	if override {
		if t.WorktreeState != "present" || t.Worktree == nil {
			return empty, api(ports.ErrChecksRequired)
		}
	} else if t.Summary.State != "completed" || t.Summary.Blocker != nil {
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
		if row.Stop && (!override || !t.Stop) {
			return api(ports.ErrStopped)
		}
		if row.Revision != t.Revision || !sameTask(row.Summary.Task, t.Summary.Task) || row.Product == nil || row.Product.ID != t.Product.ID {
			return api(ports.ErrBindingChanged)
		}
		if row.Spec.CheckFiles != nil && row.WorktreeState == "present" {
			if row.Worktree == nil {
				return api(ports.ErrBindingChanged)
			}
			return verification.RequireCheckFiles(ctx, a.Products, atoruntime.Worktree(*row.Worktree), row.Spec)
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
	if run.Binding.Task.ID != id || run.State != ports.RunSettled || run.Child != nil || run.Outcome == nil {
		return empty, api(ports.ErrChecksRequired)
	}
	if !override && (*run.Outcome != "completed" || run.Reason != nil || (*active != t.Product.Run.RunID && (t.HostGit == nil || t.HostGit.Candidate.Run.RunID != *active))) {
		return empty, api(ports.ErrChecksRequired)
	}
	if override || t.Spec.CheckFiles != nil {
		reader, ok := a.Rows.(interface {
			RequireLandingChecks(context.Context, ports.TaskRecord) error
		})
		if !ok {
			return empty, api(ports.ErrUnsupportedCapability)
		}
		if err := reader.RequireLandingChecks(ctx, t); err != nil {
			return empty, err
		}
	}
	guard, ok := a.Rows.(interface {
		LockLandingInputs(context.Context, ports.TaskRecord, *ports.InputSnapshot) (ports.FileLease, error)
	})
	if !ok {
		return empty, api(ports.ErrUnsupportedCapability)
	}
	inputs, err := guard.LockLandingInputs(ctx, t, q.ExpectedInputs)
	if err != nil {
		return empty, err
	}
	defer inputs.Release()
	result, err := products.LandProduct(ctx, t, q, check)
	if err != nil {
		return empty, err
	}
	detail, err := json.Marshal(result)
	return ports.ControlReceipt{Task: t.Summary.Task, RunID: active, State: ports.EffectApplied, Detail: detail}, err
}
