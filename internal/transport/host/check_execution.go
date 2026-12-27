package host

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (q *LocalQueries) checkEvidence(ctx context.Context, req ports.EvidenceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.JSONDocument, error) {
	wait := req.CheckWaitSeconds
	if wait < 0 || wait > ports.CheckWaitMaxSeconds || req.CheckID != "" && !contract.ValidID(req.CheckID, "check") {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	receipt, err := waitCheckExecution(ctx, q.Store, row.Summary.Task, runID(run), req.CheckID, wait)
	if err != nil {
		return nil, err
	}
	return json.Marshal(receipt)
}

type checkWaitStore interface {
	ReadCheckExecution(context.Context, ports.TaskID, *ports.RunID, string) (ports.CheckExecution, error)
	WatchdogTarget(context.Context, ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error)
}

func waitCheckExecution(ctx context.Context, store checkWaitStore, task ports.TaskBinding, active *ports.RunID, id string, wait int) (ports.CheckExecution, error) {
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		receipt, err := store.ReadCheckExecution(ctx, task.ID, active, id)
		if err != nil || wait == 0 || receipt.State != "running" && receipt.State != "unregistered" {
			return receipt, err
		}
		if receipt.State == "unregistered" && id == "" {
			if active == nil {
				return receipt, nil
			}
			current, run, err := store.WatchdogTarget(ctx, task.ID)
			if err != nil {
				return ports.CheckExecution{}, err
			}
			next := runID(run)
			sameRun := record.Equal(active, next)
			sameGeneration := record.Equal(current.Summary.Task.Generation, task.Generation)
			if task.Kind == ports.ChildTask || task.Kind == ports.FinalTask {
				if !sameGeneration || !record.Equal(current.Summary.Task.ParentID, task.ParentID) || next != nil && !sameRun {
					return ports.CheckExecution{}, contract.Error(ports.ErrBindingChanged, &task.ID)
				}
			}
			canRegister := sameGeneration && run != nil && run.State == ports.RunRunning && !current.Stop && !run.Stop
			if !canRegister || !sameRun {
				// The previous run could have registered and finished before this snapshot.
				receipt, err = store.ReadCheckExecution(ctx, task.ID, active, "")
				if err != nil || receipt.State != "running" && (receipt.State != "unregistered" || !canRegister) {
					return receipt, err
				}
				if receipt.State == "unregistered" {
					active = next
				}
			}
		}
		id = receipt.ID
		select {
		case <-ctx.Done():
			return ports.CheckExecution{}, ctx.Err()
		case <-deadline.C:
			return receipt, nil
		case <-ticker.C:
		}
	}
}
