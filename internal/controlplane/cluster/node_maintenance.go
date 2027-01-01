package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Only conclusive rejections produce a failed command. Failures at an
// uncertain write boundary keep the reservation for observation.
func settledMaintenanceError(err error) (ports.JSONDocument, error) {
	switch code := errorCode(err); code {
	case ports.ErrInputPending, ports.ErrNotFound, ports.ErrUsage, ports.ErrInvalidSpec, ports.ErrNotResumable, ports.ErrCleanupBlocked,
		ports.ErrBusy, ports.ErrStopped, ports.ErrRuntimeDraining, ports.ErrUnsupportedCapability,
		ports.ErrProductChanged, ports.ErrHostGitConflict, ports.ErrChecksRequired, ports.ErrGuardrailViolation, ports.ErrHostPushFailed:
		return failureReceipt(code)
	default:
		return nil, err
	}
}

func (r LocalNodeRuntime) applyRecheck(ctx context.Context, t ports.ClusterTask, c ports.CommandRecord, before func(context.Context, ports.RunID, func(context.Context) error) error) (ports.JSONDocument, error) {
	var args struct {
		ChecksOnly bool `json:"checks_only"`
	}
	if before == nil || json.Unmarshal(c.Payload, &args) != nil {
		return failureReceipt(ports.ErrUsage)
	}
	if _, err := r.localTask(ctx, t); err != nil {
		if missing(err) {
			return failureReceipt(ports.ErrNotFound)
		}
		return nil, err
	}
	if err := r.syncBudget(ctx, t, nil); err != nil {
		return nil, err
	}
	id, err := record.ID("run")
	if err != nil {
		return nil, err
	}
	run := ports.RunID(id)
	var receipt ports.JSONDocument
	err = before(ctx, run, func(fenced context.Context) error {
		row, err := r.localTask(fenced, t)
		if err != nil {
			return err
		}
		row.Summary.Task = localBinding(t)
		p, err := r.Host.PrepareRecheck(fenced, row, args.ChecksOnly)
		if err == nil {
			p.RunID = run
			_, err = r.Store.PrepareRun(fenced, p)
		}
		if err != nil {
			receipt, err = settledMaintenanceError(err)
			return err
		}
		l, err := r.Launcher.Launch(fenced, p)
		switch l.State {
		case ports.EffectApplied:
			receipt, err = launchReceipt(t, run)
			return err
		case ports.EffectNotIssued, ports.EffectRejected:
			receipt, err = failureReceipt(ports.ErrLaunchFailed)
			return err
		default:
			return contract.Error(ports.ErrExecutionUnknown, &t.Task.ID)
		}
	})
	return receipt, err
}

func (r LocalNodeRuntime) reconcileRecheck(ctx context.Context, t ports.ClusterTask, j ports.JournalEntry) (ports.EffectState, *ports.RunID, ports.JSONDocument, error) {
	noLaunch := func() (ports.EffectState, *ports.RunID, ports.JSONDocument, error) {
		doc, err := failureReceipt(ports.ErrLaunchFailed)
		return ports.EffectNotIssued, j.RunID, doc, err
	}
	if j.RunID == nil {
		return noLaunch()
	}
	run, err := r.Store.Run(ctx, *j.RunID)
	if missing(err) {
		return noLaunch()
	}
	if err != nil {
		return ports.EffectUnknown, nil, nil, err
	}
	if run.Binding.Task.ID != t.Placement.LocalTaskID || run.Kind != ports.RunRecheck ||
		run.Preparation == nil || !run.Preparation.VerificationOnly {
		return ports.EffectUnknown, nil, nil, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	if unissued, err := r.closeUnissuedRun(ctx, t, run); err != nil {
		return ports.EffectUnknown, nil, nil, err
	} else if unissued {
		return noLaunch()
	}
	launch, err := r.Launcher.ReconcileLaunch(ctx, ports.RunPreparation{Task: localBinding(t), RunID: *j.RunID, Kind: ports.RunRecheck})
	if err != nil {
		return ports.EffectUnknown, nil, nil, err
	}
	switch launch.State {
	case ports.EffectApplied:
		doc, err := launchReceipt(t, *j.RunID)
		return ports.EffectApplied, j.RunID, doc, err
	case ports.EffectNotIssued, ports.EffectRejected:
		return noLaunch()
	default:
		return ports.EffectUnknown, nil, nil, nil
	}
}
