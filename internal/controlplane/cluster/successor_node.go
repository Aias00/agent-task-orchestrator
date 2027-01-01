package cluster

import (
	"context"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type SuccessorNodeRequest struct {
	Target      ports.TaskBinding
	Change      contract.SuccessorChange
	Head        *ports.BudgetHead
	HandoffRefs []task.HandoffRef
}
type SuccessorNodeRead struct {
	Record      ports.TaskRecord
	Observation task.StallObservation
	Evidence    task.TakeoverEvidence
	Inventory   []ports.Participation
	Seed        *ports.BudgetHistory
	Snapshot    ports.BudgetSnapshot
	Spec        ports.SHA256
	Projections []ports.SHA256
}
type successorNodeRPC interface {
	ReadSuccessor(context.Context, ports.NodeBinding, SuccessorNodeRequest) (SuccessorNodeRead, error)
}

func (c RPCClient) ReadSuccessor(ctx context.Context, b ports.NodeBinding, q SuccessorNodeRequest) (SuccessorNodeRead, error) {
	return callRPC[SuccessorNodeRead](c, ctx, b, "successor_read", q)
}

func (s Service) readSuccessorNode(ctx context.Context, b ports.TaskBinding, change contract.SuccessorChange, head *ports.BudgetHead, refs ...task.HandoffRef) (SuccessorNodeRead, error) {
	var zero SuccessorNodeRead
	rpc, ok := s.NodesRPC.(successorNodeRPC)
	if !ok || b.Node == nil || b.LocalTaskID == nil {
		return zero, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	call, cancel := context.WithTimeout(ctx, s.RPCTimeout)
	defer cancel()
	read, err := rpc.ReadSuccessor(call, *b.Node, SuccessorNodeRequest{Target: b, Change: change, Head: head, HandoffRefs: refs})
	if err != nil {
		return zero, err
	}
	location, err := task.ExecutionLocation(b, read.Evidence.Location.Site.Instance)
	if err != nil || read.Evidence.Location != location || !reflect.DeepEqual(read.Record.Summary.Task, b) || read.Record.Spec.Repo != b.Repository || !contract.ValidSHA(read.Spec) || read.Evidence.Spec != read.Record.Spec.Digest || read.Evidence.Version.JournalCursor <= 0 ||
		(head == nil) != (read.Seed != nil) || head != nil && *head != read.Snapshot.Head || read.Snapshot.Head.Location != location || read.Snapshot.Head.Contract != read.Record.Spec.Digest {
		return zero, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	return read, nil
}

func (n *Node) ReadSuccessor(ctx context.Context, binding ports.NodeBinding, q SuccessorNodeRequest) (SuccessorNodeRead, error) {
	var zero SuccessorNodeRead
	b := q.Target
	bad := contract.Error(ports.ErrBindingChanged, &b.ID)
	if err := n.verifyBinding(binding, false); err != nil {
		return zero, err
	}
	if b.Node == nil || *b.Node != binding || b.LocalTaskID == nil || !contract.ValidID(string(b.ID), "task") || !contract.ValidID(string(*b.LocalTaskID), "task") {
		return zero, bad
	}
	rt, ok := n.Runtime.(LocalNodeRuntime)
	if !ok {
		return zero, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := n.SuccessorReady(ctx, binding); err != nil {
		return zero, err
	}
	reader, ok := rt.Host.(interface {
		ReadSuccessorNode(context.Context, SuccessorNodeRequest) (SuccessorNodeRead, error)
	})
	journal, hasCursor := n.Journal.(interface {
		SuccessorCursor(context.Context, ports.TaskID) (int64, error)
	})
	if !ok || !hasCursor {
		return zero, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	lease, err := n.Journal.LockTask(ctx, b.ID)
	if err != nil {
		return zero, err
	}
	defer lease.Release()
	var version int64
	switch b.Kind {
	case ports.StandaloneTask:
		t, err := n.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return zero, err
		}
		if !reflect.DeepEqual(t.Task, b) || t.Placement.Reserved || t.PublishRun != nil || t.Status != "blocked" && t.Status != "stopped" {
			return zero, bad
		}
		if err = n.checkPlacement(ctx, t); err != nil {
			return zero, err
		}
		if _, err = rt.localTask(ctx, t); err != nil {
			return zero, err
		}
		version = t.Version
	case ports.ChildTask:
		if n.Parent == nil || b.ParentID == nil || *b.LocalTaskID != b.ID {
			return zero, bad
		}
		p, err := n.Parent.Authority.Parent(ctx, *b.ParentID)
		if err != nil {
			return zero, err
		}
		ch, err := childSnapshot(p, b.ChildName)
		if err != nil {
			return zero, err
		}
		if ch.Task.ID != b.ID || b.Generation == nil || *b.Generation != ch.Generation || b.ControlEpoch == nil || *b.ControlEpoch != p.Epoch || p.Definition.Placement(b.ChildName, false) != binding.Node || p.Definition.NodeRepositories[binding.Node] != b.Repository {
			return zero, bad
		}
		version = int64(p.Epoch)
	default:
		return zero, bad
	}
	cursor, err := journal.SuccessorCursor(ctx, b.ID)
	if err != nil {
		return zero, err
	}
	read, err := reader.ReadSuccessorNode(ctx, q)
	if err != nil {
		return zero, err
	}
	run, err := n.Journal.LastRun(ctx, b.ID)
	if err != nil {
		return zero, err
	}
	if run == nil || *run != read.Evidence.Binding.Run {
		return zero, bad
	}
	read.Evidence.Version.JournalCursor = cursor
	read.Evidence.Version.Placement, err = task.EvidenceDigest("cluster_successor_placement/v1", []any{b, version, cursor, run, read.Evidence.Location})
	return read, err
}

type successorAccess struct {
	target          ports.TaskBinding
	principal       ports.PrincipalID
	site            ports.ExecutionSite
	policy, lineage ports.SHA256
	history         []ports.Participation
	spec            ports.SHA256
}

func (a successorAccess) History(_ context.Context, b ports.TaskBinding, lineage ports.SHA256) ([]ports.Participation, ports.SHA256, error) {
	if !reflect.DeepEqual(a.target, b) || a.lineage != lineage {
		return nil, "", contract.Error(ports.ErrBindingChanged, nil)
	}
	h, err := task.EvidenceDigest("cluster_successor_history/v1", []any{a.history, lineage})
	return a.history, h, err
}

func (a successorAccess) Grant(_ context.Context, b ports.TaskBinding, slot ports.ParticipantSlot) (ports.RoleGrant, error) {
	if !reflect.DeepEqual(a.target, b) {
		return ports.RoleGrant{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return ports.RoleGrant{ParticipantSlot: slot, Policy: a.policy, Principal: a.principal, Repository: b.Repository.Key, Site: a.site}, nil
}

func (a successorAccess) CheckPlacement(_ context.Context, c ports.Caller, b ports.TaskBinding, spec ports.FrozenSpec, g ports.RoleGrant) (ports.SHA256, error) {
	if !reflect.DeepEqual(a.target, b) || a.spec != spec.Digest || c.Principal != a.principal || g.Site != a.site || spec.Repo != b.Repository {
		return "", contract.Error(ports.ErrBindingChanged, nil)
	}
	return a.policy, nil
}

// SuccessorReady is checked inside each successor-only operation. Legacy
// direct nodes have no execution budget proxy and must fail before mutation.
func (n *Node) SuccessorReady(ctx context.Context, b ports.NodeBinding) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := n.verifyBinding(b, false); err != nil {
		return err
	}
	rt, ok := n.Runtime.(LocalNodeRuntime)
	launcher, enabled := rt.Launcher.(interface{ ExecutionBudgetAuthority() ports.BudgetAuthority })
	if !ok || !enabled || launcher.ExecutionBudgetAuthority() == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return nil
}

// Distinct operation names prevent an old node from interpreting a successor
// command as an ordinary submission after a rollback or endpoint switch.
type successorExecutionRPC interface {
	ApplySuccessor(context.Context, ports.NodeBinding, ports.LeaseCommand) (ports.CommandRecord, error)
	ReconcileSuccessor(context.Context, ports.NodeBinding, ports.TaskLease) (ports.StatusView, error)
}

func (c RPCClient) ApplySuccessor(ctx context.Context, b ports.NodeBinding, q ports.LeaseCommand) (ports.CommandRecord, error) {
	return callRPC[ports.CommandRecord](c, ctx, b, "successor_apply", q)
}

func (c RPCClient) ReconcileSuccessor(ctx context.Context, b ports.NodeBinding, q ports.TaskLease) (ports.StatusView, error) {
	return callRPC[ports.StatusView](c, ctx, b, "successor_reconcile", q)
}

func (n *Node) ApplySuccessor(ctx context.Context, b ports.NodeBinding, q ports.LeaseCommand) (ports.CommandRecord, error) {
	if err := n.SuccessorReady(ctx, b); err != nil {
		return ports.CommandRecord{}, err
	}
	return n.Apply(ctx, b, q)
}

func (n *Node) ReconcileSuccessor(ctx context.Context, b ports.NodeBinding, q ports.TaskLease) (ports.StatusView, error) {
	if err := n.SuccessorReady(ctx, b); err != nil {
		return ports.StatusView{}, err
	}
	return n.Reconcile(ctx, b, q)
}
