package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// The task lock excludes an admission still in progress. RecordPrepared
// precedes issue, and the local launch intent precedes process creation.
// Neither a reservation nor a settled task alone proves process creation.
func (r LocalNodeRuntime) reconcileWorkerLaunch(ctx context.Context, t ports.ClusterTask, j ports.JournalEntry) (ports.EffectState, *ports.RunID, ports.JSONDocument, error) {
	failed := func() (ports.EffectState, *ports.RunID, ports.JSONDocument, error) {
		doc, err := failureReceipt(ports.ErrLaunchFailed)
		return ports.EffectNotIssued, j.RunID, doc, err
	}
	view, err := r.InspectStandalone(ctx, t)
	if err != nil {
		return ports.EffectUnknown, nil, nil, err
	}
	if view.Run == nil || j.PreviousRunID != nil && view.Run.Binding.RunID == *j.PreviousRunID {
		var status record.ClusterObservation
		if json.Unmarshal(view.Document, &status) != nil || status.Execution.State != "idle" || !status.Execution.Verified {
			return ports.EffectUnknown, nil, nil, nil
		}
		if view.Run == nil && j.PreviousRunID != nil || j.RunID != nil && j.PreviousRunID != nil && *j.RunID == *j.PreviousRunID {
			return ports.EffectUnknown, nil, nil, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
		}
		if j.RunID != nil {
			if _, e := r.Store.Run(ctx, *j.RunID); e == nil {
				return ports.EffectUnknown, nil, nil, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
			} else if !missing(e) {
				return ports.EffectUnknown, nil, nil, e
			}
		}
		return failed()
	}
	id := view.Run.Binding.RunID
	run, err := r.Store.Run(ctx, id)
	if err != nil {
		return ports.EffectUnknown, nil, nil, err
	}
	if run.Binding.Task.ID != t.Placement.LocalTaskID || j.RunID != nil && id != *j.RunID {
		return ports.EffectUnknown, nil, nil, contract.Error(ports.ErrBindingChanged, &t.Task.ID)
	}
	if unissued, err := r.closeUnissuedRun(ctx, t, run); err != nil {
		return ports.EffectUnknown, nil, nil, err
	} else if unissued {
		return failed()
	}
	if run.Launch != nil && !run.Launch.Claimed {
		receipt := run.Launch.Receipt
		if receipt.State == "" {
			if r.Launcher == nil {
				return ports.EffectUnknown, nil, nil, contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
			}
			receipt, err = r.Launcher.ReconcileLaunch(ctx, ports.RunPreparation{Task: localBinding(t), RunID: id, Kind: run.Kind})
			if err != nil {
				return ports.EffectUnknown, nil, nil, err
			}
		}
		switch receipt.State {
		case ports.EffectNotIssued, ports.EffectRejected:
			return failed()
		case ports.EffectApplied:
		default:
			return ports.EffectUnknown, nil, nil, nil
		}
	} else if run.State != ports.RunSettled && !(view.Execution.Current && view.Execution.Activity == ports.ObservationWitnessed) {
		return ports.EffectUnknown, nil, nil, nil
	}
	data, err := appliedReceipt(map[string]any{"local_task_id": t.Placement.LocalTaskID, "run_id": id, "reconciled": true})
	return ports.EffectApplied, &id, data, err
}

// Called under the journal task lock after matching the command's run.
// An issue requires a durable intent. Close an interrupted preparation
// through expected-run STOP, then verify settlement before releasing capacity.
func (r LocalNodeRuntime) closeUnissuedRun(ctx context.Context, t ports.ClusterTask, run ports.RunRecord) (bool, error) {
	if run.Launch != nil || run.Executor != nil {
		return false, nil
	}
	if run.State == ports.RunLaunching && run.Preparation != nil {
		id := run.Binding.RunID
		if err := r.Host.Stop(ctx, localBinding(t), &id); err != nil {
			return false, err
		}
		var err error
		run, err = r.Store.Run(ctx, id)
		if err != nil {
			return false, err
		}
	}
	if run.State != ports.RunSettled || run.Executor != nil || run.Launch != nil {
		return false, contract.Error(ports.ErrExecutionUnknown, &t.Task.ID)
	}
	return true, nil
}
