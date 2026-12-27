package cluster

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type graphRepairLeases interface {
	ClaimGraphRepair(context.Context, ports.TaskID, ports.OwnerID, time.Duration) (ports.TaskLease, error)
}

func (s *ParentScheduler) GraphRepair(ctx context.Context, c ports.Caller, k ports.RequestKey, r ports.GraphRepair, apply bool) (ports.GraphReceipt, error) {
	if !apply {
		return s.Engine.GraphRepairLeased(ctx, c, k, r, false, nil)
	}
	leases, ok := s.Authority.(graphRepairLeases)
	if !ok {
		return ports.GraphReceipt{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	lease, err := leases.ClaimGraphRepair(ctx, r.Target.TaskID, s.Owner, s.LeaseDuration)
	if err != nil {
		return ports.GraphReceipt{}, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.RPCTimeout)
		defer cancel()
		_ = s.Authority.ReleaseParent(ctx, lease)
	}()
	return s.Engine.GraphRepairLeased(ctx, c, k, r, true, &lease)
}

func (s *ParentScheduler) Facts(p ports.ParentSnapshot, target ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
	return parent.TeamFacts(p, target)
}
