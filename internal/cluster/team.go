package cluster

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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

// Rework previews or atomically applies targeted rework on an ordinary cluster
// parent task using PostgreSQL parent leases and SaveTransition without
// requiring optional project collaboration services.
func (s Service) Rework(ctx context.Context, scheduler *ParentScheduler, c ports.Caller, req ports.ParentReworkRequest) (ports.GraphReceipt, error) {
	if scheduler == nil || req.ChildTaskID == "" {
		return ports.GraphReceipt{}, contract.Error(ports.ErrUsage, nil)
	}
	childID := req.ChildTaskID
	target := ports.TaskTarget{TaskID: req.Target.TaskID, ChildTaskID: &childID}
	_, p, ch, err := s.target(ctx, c, ports.OpStatus, target, "")
	if err != nil {
		return ports.GraphReceipt{}, err
	}
	if p == nil || ch == nil {
		return ports.GraphReceipt{}, contract.Error(ports.ErrNotFound, nil)
	}
	if req.Apply {
		if _, _, _, err := s.target(ctx, c, ports.OpResume, target, ""); err != nil {
			return ports.GraphReceipt{}, err
		}
		if _, _, _, err := s.target(ctx, c, ports.OpInputAdd, target, ""); err != nil {
			return ports.GraphReceipt{}, err
		}
		if req.Impact == "" {
			return ports.GraphReceipt{}, contract.Error(ports.ErrUsage, &p.Task.ID)
		}
	}
	facts, err := scheduler.Facts(*p, ports.TeamTaskTarget{TaskID: p.Task.ID, ChildTaskID: &childID})
	if err != nil {
		return ports.GraphReceipt{}, err
	}
	graphReq := ports.GraphRepair{
		Target:     ports.TeamTaskTarget{TaskID: p.Task.ID, ChildTaskID: &childID},
		Expected:   facts.GraphRevision,
		Epoch:      facts.Epoch,
		Generation: facts.Generation,
		Run:        facts.Run,
		Product:    facts.Product,
		Criterion:  req.Criterion,
		Reason:     req.Reason,
		Impact:     req.Impact,
		Final:      req.Final,
	}
	if req.Expected != nil {
		graphReq.Expected = *req.Expected
	}
	if req.ExpectedEpoch != nil {
		graphReq.Epoch = *req.ExpectedEpoch
	}
	if req.Generation != nil {
		graphReq.Generation = *req.Generation
	}
	if req.Run != nil {
		graphReq.Run = req.Run
	}
	if req.Product != "" {
		graphReq.Product = req.Product
	}
	key := ports.RequestKey("rework-preview")
	if req.Key != nil {
		key = *req.Key
	} else if req.Apply {
		id, err := contract.NewID("request")
		if err != nil {
			return ports.GraphReceipt{}, err
		}
		key = ports.RequestKey(id)
	}
	return scheduler.GraphRepair(ctx, c, key, graphReq, req.Apply)
}

func (s *ParentScheduler) Facts(p ports.ParentSnapshot, target ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
	return parent.TeamFacts(p, target)
}
