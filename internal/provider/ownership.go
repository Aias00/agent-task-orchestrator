package provider

import (
	"context"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ChildOwnership binds the platform's gated process starts to one durable run.
// Keep one instance per executor and pass its hooks to worker, check and review
// calls. The owner calls Clear after the final result and before settlement.
type ChildOwnership struct {
	Run       ports.RunBinding
	Tasks     ports.TaskRows
	Runtime   ports.LocalRunTx
	Inspector ports.ProcessInspector
	mu        sync.Mutex
}

// Hooks retire an earlier process only after independent proof that its
// PID/birth identity and group are gone. The new process stays gated until
// the owner records its identity and the platform verifies STOP again.
func (o *ChildOwnership) Hooks(ctx context.Context, hooks ports.ExecHooks) ports.ExecHooks {
	bound := hooks
	bound.Started = func(group ports.ProcessGroup) error {
		if group.Leader.PID <= 1 || group.Leader.Birth == "" || group.PGID != group.Leader.PID {
			return contract.Error(ports.ErrCleanupBlocked, nil)
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		if err := o.clear(ctx); err != nil {
			return err
		}
		if hooks.Started != nil {
			if err := hooks.Started(group); err != nil {
				return err
			}
		}
		return o.Runtime.RecordChild(ctx, o.Run, &group.Leader)
	}
	return bound
}

func (o *ChildOwnership) Clear(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.clear(ctx)
}

func (o *ChildOwnership) clear(ctx context.Context) error {
	if o.Tasks == nil || o.Runtime == nil || o.Inspector == nil || o.Run.RunID == "" || o.Run.Owner == "" {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	row, err := o.Tasks.Run(wait, o.Run.RunID)
	if err != nil {
		return err
	}
	if row.State != ports.RunRunning || row.Binding.Task.ID != o.Run.Task.ID || row.Binding.RunID != o.Run.RunID ||
		row.Binding.Owner != o.Run.Owner || row.Binding.OwnerEpoch != nil && !equal(row.Binding.OwnerEpoch, o.Run.OwnerEpoch) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if row.Child == nil {
		return nil
	}
	obs, err := o.Inspector.Inspect(wait, *row.Child)
	if err != nil || obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessExited && obs.Disposition != ports.ProcessOther {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	members, err := o.Inspector.Members(wait, row.Child.PID)
	if err != nil || len(members) != 0 {
		return contract.Error(ports.ErrCleanupBlocked, nil)
	}
	return o.Runtime.RecordChild(wait, o.Run, nil)
}
