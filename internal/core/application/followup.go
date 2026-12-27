package application

import (
	"context"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
)

func (a *Local) followupReceipt(ctx context.Context, binding ports.TaskBinding) (ports.SubmissionReceipt, error) {
	queue, ok := a.Rows.(ports.LocalFollowups)
	if !ok {
		return ports.SubmissionReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	status, err := queue.Followup(ctx, binding.ID, a.FollowupVersion)
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	if status == nil {
		return ports.SubmissionReceipt{}, api(ports.ErrRequestUnresolved)
	}
	detail, err := contract.Encode(map[string]any{"dispatch": "queued", "after_task_id": status.After, "sequence": status.Sequence})
	if err == nil {
		ports.BindIngress(ctx, binding, nil, nil)
	}
	return ports.SubmissionReceipt{Task: binding, Detail: detail}, err
}

func (a *Local) preflightFollowup(ctx context.Context, row ports.TaskRecord) error {
	if row.Worktree == nil {
		return api(ports.ErrNotResumable)
	}
	if _, err := a.Worktrees.Verify(ctx, atoruntime.Worktree(*row.Worktree)); err != nil {
		return err
	}
	return a.preflight(ctx, row.Spec)
}

func (a *Local) launchFollowup(ctx context.Context, row ports.TaskRecord, manual bool) (ports.ControlReceipt, error) {
	queue := a.Rows.(ports.LocalFollowups)
	prepared, err := queue.PrepareFollowup(ctx, row.Summary.Task.ID, a.FollowupVersion, manual)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	receipt := a.launch(ctx, prepared)
	return receiptFor(prepared.Task, &prepared.RunID, receipt.State, launchDetail(receipt)), nil
}

func (a *Local) resumeFollowup(ctx context.Context, row ports.TaskRecord, intent *ports.RequestIntent) (ports.ControlReceipt, error) {
	b := row.Summary.Task
	preflight := func(ctx context.Context) error {
		status, err := a.Rows.(ports.LocalFollowups).Followup(ctx, b.ID, a.FollowupVersion)
		if err != nil {
			return err
		}
		if status != nil && status.Reason != "" {
			return contract.ErrorDetail(ports.ErrBusy, &b.ID, status.Reason)
		}
		return a.preflightFollowup(ctx, row)
	}
	return perform(ctx, a, intent, preflight, func(ctx context.Context) (ports.ControlReceipt, error) {
		out, err := a.launchFollowup(ctx, row, true)
		if err == nil && (out.State == ports.EffectUnknown || out.State == ports.EffectPrepared) {
			err = contract.Error(ports.ErrRequestUnresolved, &b.ID)
		}
		return out, err
	}, nil, decodeControl(b))
}

// DispatchFollowups services only frozen standalone work explicitly queued by
// the local operator. Admission and the single launch reservation are durable.
func (a *Local) DispatchFollowups(ctx context.Context) error {
	queue, ok := a.Rows.(ports.LocalFollowups)
	if !ok || a.NodeStore || a.FollowupVersion == "" {
		return nil
	}
	ids, err := queue.PendingFollowups(ctx)
	if err != nil {
		return err
	}
	var issues error
	for _, id := range ids {
		call, cancel := rpc(ctx)
		row, err := a.Rows.Task(call, id)
		if err == nil {
			err = a.preflightFollowup(call, row)
		}
		if err == nil {
			_, err = a.launchFollowup(call, row, false)
		}
		cancel()
		if err != nil && !ports.Is(err, ports.ErrBusy) && !ports.Is(err, ports.ErrNotResumable) && !ports.Is(err, ports.ErrRuntimeDraining) {
			issues = errors.Join(issues, contract.PublicError(err))
		}
	}
	return issues
}
