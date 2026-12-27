package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
)

func (a *Local) RemoteDelivery(ctx context.Context, caller ports.Caller, id ports.TaskID, ref, request string) (ports.RemoteDeliveryReceipt, error) {
	var out ports.RemoteDeliveryReceipt
	if !trustedLocal(caller) || a.NodeStore {
		return out, api(ports.ErrTaskControlUnsupported)
	}
	if !contract.ValidRemoteDeliveryRef(ref) || (request != "" && !contract.ValidRequestKey(request)) {
		return out, api(ports.ErrUsage)
	}
	row, other, err := a.selectTask(ctx, caller, ports.OpStatus, ports.TaskTarget{TaskID: id})
	if err != nil {
		return out, err
	}
	if other != nil || a.RemoteDeliveryJournal == nil || a.RemoteDeliveryOrigin == nil || a.Locks == nil || a.ResolveRepository == nil {
		return out, api(ports.ErrTaskControlUnsupported)
	}
	repo := row.Summary.Task.Repository
	resolved, err := a.ResolveRepository(ctx, repo.Root)
	if err != nil || resolved.Root != repo.Root || resolved.Key != repo.Key {
		return out, api(ports.ErrInvalidRepo)
	}
	path, err := atoruntime.WorktreeLockPath(a.StateRoot, id)
	if err != nil {
		return out, err
	}
	lease, err := a.Locks.Acquire(ctx, path+".remote-delivery", true)
	if err != nil {
		return out, err
	}
	defer lease.Release()
	origin, probe, err := a.RemoteDeliveryOrigin(ctx, resolved)
	if err != nil {
		return out, err
	}
	var key ports.SHA256
	if request != "" {
		key = contract.SHA256([]byte(request))
	}
	out, err = a.RemoteDeliveryJournal.OpenRemoteDelivery(ctx, id, ports.RemoteDeliveryTarget{Ref: ref, Origin: origin}, key)
	if err != nil || key == "" || out.State != "reconciling" {
		return out, err
	}
	observation := probe(ctx, out.Source, ref)
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return a.RemoteDeliveryJournal.FinishRemoteDelivery(ctx, out.RemoteDeliveryScope, key, observation)
}
