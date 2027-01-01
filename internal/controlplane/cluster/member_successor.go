package cluster

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type memberAuthority interface {
	graphRepairLeases
	ReleaseParent(context.Context, ports.TaskLease) error
	SuccessorHead(context.Context, ports.TaskBinding) (*ports.BudgetSnapshot, task.SuccessorIdentity, error)
	CommitMemberSuccessor(context.Context, ports.ParentTransition, task.FrozenTransfer, *ports.BudgetHistory) error
}

func (s Service) memberSuccessor(ctx context.Context, c ports.Caller, action string, r task.SuccessorRequest) (any, error) {
	store, ok := s.Authority.(memberAuthority)
	access, granted := s.Auth.(Grants)
	if ptr, yes := s.Auth.(*Grants); yes && ptr != nil {
		access, granted = *ptr, true
	}
	if !ok || !granted || s.StandaloneOnly {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &r.Task)
	}
	backend := parent.MemberBackend{Authority: s.Authority, Auth: s.Auth, View: successorView, Commit: store.CommitMemberSuccessor}
	if action == "create" {
		if _, err := s.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpResume, Task: &ports.TaskTarget{TaskID: r.Task}}); err != nil {
			return nil, err
		}
		owner, err := contract.NewID("controller")
		if err != nil {
			return nil, err
		}
		lease, err := store.ClaimGraphRepair(ctx, r.Task, ports.OwnerID(owner), max(30*time.Second, 3*s.RPCTimeout))
		if err != nil {
			return nil, err
		}
		backend.Lease = &lease
		defer func() {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.RPCTimeout)
			defer cancel()
			_ = store.ReleaseParent(release, lease)
		}()
	}
	backend.Read = func(ctx context.Context, p ports.ParentSnapshot, b ports.TaskBinding, change contract.SuccessorChange) (out parent.MemberRead, err error) {
		if err = s.ActionPolicy.Require(ports.PolicyTaskAdmission, &r.Task); err != nil {
			return out, err
		}
		node := p.Definition.Placement(b.ChildName, false)
		remote, err := (RemoteBackend{Inventory: s.Authority}).node(ctx, node)
		if err != nil {
			return out, err
		}
		b.Node, b.Repository, b.LocalTaskID = &remote.Binding, p.Definition.NodeRepositories[node], &b.ID
		if _, err = access.placedMember(ctx, p, b); err != nil {
			return out, err
		}
		snap, _, err := store.SuccessorHead(ctx, b)
		if err != nil {
			return out, err
		}
		var head *ports.BudgetHead
		if snap != nil {
			head = &snap.Head
		}
		read, err := s.readSuccessorNode(ctx, b, change, head, r.HandoffRefs...)
		if err != nil {
			return out, err
		}
		if snap != nil {
			read.Snapshot = *snap
		}
		site := read.Evidence.Location.Site
		policy, err := access.SuccessorPolicy(ctx, c.Principal, b, site)
		if err != nil {
			return out, err
		}
		resolver := successorAccess{target: b, principal: c.Principal, site: site, policy: policy, lineage: read.Evidence.Version.History, history: read.Inventory, spec: read.Spec}
		return parent.MemberRead{Deliverable: clusterDeliverable, Select: func(source *task.StandaloneSuccessorRead, w task.SuccessorWitness) error {
			var err error
			source.Selections, err = clusterSelections(c, b, w, source.Evidence, read.Projections, r.HandoffRefs)
			return err
		}, Record: read.Record, Observation: read.Observation, Evidence: read.Evidence, Snapshot: read.Snapshot, Seed: read.Seed, Access: resolver, Policy: policy}, nil
	}
	return backend.Successor(ctx, c, action, r)
}

// Never fall back to an ordinary submit RPC for an overlaid member. Legacy
// nodes ignore unknown graph fields and would dispatch the original agent.
type memberLaunchRPC interface {
	LaunchSuccessorMember(context.Context, ports.NodeBinding, ports.ParentFence, ports.RunKind) (ports.RunID, error)
	SyncSuccessorMember(context.Context, ports.NodeBinding, ports.ParentFence) error
}

func (c RPCClient) LaunchSuccessorMember(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, route ports.RunKind) (ports.RunID, error) {
	op := "workflow_successor_submit"
	if route == ports.RunResume {
		op = "workflow_successor_resume"
	} else if route != ports.RunInitial {
		return "", contract.Error(ports.ErrUsage, &f.ParentID)
	}
	return callRPC[ports.RunID](c, ctx, b, op, f)
}

func (c RPCClient) SyncSuccessorMember(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) error {
	_, err := callRPC[struct{}](c, ctx, b, "workflow_successor_input", f)
	return err
}

func (n *Node) LaunchSuccessorMember(ctx context.Context, b ports.NodeBinding, f ports.ParentFence, route ports.RunKind) (ports.RunID, error) {
	if err := n.SuccessorReady(ctx, b); err != nil {
		return "", err
	}
	if route != ports.RunResume && route != ports.RunInitial {
		return "", contract.Error(ports.ErrUsage, &f.ParentID)
	}
	return n.launchChild(ctx, b, f, route)
}

func (n *Node) SyncSuccessorMember(ctx context.Context, b ports.NodeBinding, f ports.ParentFence) error {
	if err := n.SuccessorReady(ctx, b); err != nil {
		return err
	}
	return n.SyncChildInput(ctx, b, f)
}
