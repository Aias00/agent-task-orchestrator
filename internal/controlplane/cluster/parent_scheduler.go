package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type ParentSchedulerAuthority interface {
	ports.ParentAuthority
	ports.ClusterParentTx
	RenewParent(context.Context, ports.TaskLease, time.Duration) (ports.TaskLease, error)
	ReleaseParent(context.Context, ports.TaskLease) error
}

type MemberCommandReconciler interface {
	ReconcileMemberControl(context.Context, ports.NodeBinding, ports.ParentFence, ports.CommandID, ports.CommandKind) (ports.ControlReceipt, error)
}

type ParentScheduler struct {
	Authority     ParentSchedulerAuthority
	Engine        *parent.Engine
	Backend       RemoteBackend
	Owner         ports.OwnerID
	LeaseDuration time.Duration
	RPCTimeout    time.Duration
	cursor        *ports.TaskID
}

func NewParentScheduler(a ParentSchedulerAuthority, inventory interface {
	NodeInventory(context.Context) ([]ports.NodeObservation, error)
},
	nodes ports.NodeRPC, owner ports.OwnerID, leaseDuration, rpcTimeout time.Duration) *ParentScheduler {
	s := &ParentScheduler{Authority: a, Owner: owner, LeaseDuration: leaseDuration, RPCTimeout: rpcTimeout}
	s.Backend = RemoteBackend{Authority: a, Inventory: inventory, Nodes: nodes, Timeout: rpcTimeout, Renew: func(ctx context.Context, l ports.TaskLease) error {
		_, err := a.RenewParent(ctx, l, leaseDuration)
		return err
	}}
	s.Engine = &parent.Engine{Authority: a, Backend: s.Backend, Integration: s.Backend,
		Resources: parent.ParallelResourceSource{Inventory: inventory}}
	return s
}

// Tick is called by one controller loop. Other controllers take independent
// leases. A cursor avoids favoring a permanently unresolved low-ID parent.
func (s *ParentScheduler) Tick(ctx context.Context) (worked bool, err error) {
	if s.Owner == "" || s.RPCTimeout <= 0 || s.LeaseDuration <= s.RPCTimeout {
		return false, contract.Error(ports.ErrUsage, nil)
	}
	l, err := s.Authority.ClaimParent(ctx, s.Owner, s.cursor, s.LeaseDuration)
	if err != nil {
		return false, err
	}
	if l == nil && s.cursor != nil {
		s.cursor = nil
		l, err = s.Authority.ClaimParent(ctx, s.Owner, nil, s.LeaseDuration)
	}
	if err != nil || l == nil {
		return false, err
	}
	s.cursor = &l.TaskID
	return s.advance(ctx, l)
}

// TickParent drives only the requested embedded workflow. A busy lease
// means another controller is already observing it, not that it is settled.
func (s *ParentScheduler) TickParent(ctx context.Context, id ports.TaskID) (bool, error) {
	a, ok := s.Authority.(interface {
		ClaimActiveParent(context.Context, ports.TaskID, ports.OwnerID, time.Duration) (*ports.TaskLease, bool, error)
	})
	if !ok || id == "" || s.Owner == "" || s.RPCTimeout <= 0 || s.LeaseDuration <= s.RPCTimeout {
		return false, contract.Error(ports.ErrUsage, nil)
	}
	lease, active, err := a.ClaimActiveParent(ctx, id, s.Owner, s.LeaseDuration)
	if err != nil || lease == nil {
		return active, err
	}
	return s.advance(ctx, lease)
}

func (s *ParentScheduler) advance(ctx context.Context, l *ports.TaskLease) (worked bool, err error) {
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.RPCTimeout)
		defer cancel()
		if releaseErr := s.Authority.ReleaseParent(c, *l); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release parent lease for %s: %w", l.TaskID, releaseErr))
		}
	}()
	p, err := s.Authority.Parent(ctx, l.TaskID)
	if err != nil {
		return true, err
	}
	f := ports.ParentFence{ParentID: l.TaskID, Owner: l.Owner, Fence: l.Epoch, ControlEpoch: p.Epoch}
	cmd, err := s.Authority.BeginParentCommand(ctx, f)
	if err != nil {
		return true, err
	}
	if cmd != nil {
		if err = s.command(ctx, *l, p, *cmd); err != nil {
			return true, err
		}
	}
	return true, s.Engine.TickLeased(ctx, *l)
}

func (s *ParentScheduler) command(ctx context.Context, l ports.TaskLease, p ports.ParentSnapshot, cmd ports.ParentCommand) error {
	var result any
	var err error
	switch cmd.Kind {
	case ports.CommandStop:
		if !p.Stop || p.Epoch != cmd.Target.ControlEpoch {
			err = contract.Error(ports.ErrStaleRequest, &p.Task.ID)
		} else {
			result = map[string]any{"stop_requested": true, "parent_task_id": p.Task.ID}
		}
	case ports.CommandResume, ports.CommandAccept, ports.CommandResolve, ports.CommandRecheck:
		var args struct {
			Product    ports.ProductID  `json:"product_id"`
			Run        ports.RunID      `json:"run_id"`
			Generation ports.Generation `json:"generation"`
			Input      ports.SHA256     `json:"input_sha256"`
			Commit     ports.GitOID     `json:"commit"`
			Evidence   string           `json:"evidence"`
			ChecksOnly bool             `json:"checks_only"`
			Occurrence string           `json:"occurrence_id"`
			Origin     ports.Origin     `json:"_decision_origin"`
			Automatic  bool             `json:"automatic"`
		}
		if json.Unmarshal(cmd.Arguments, &args) != nil {
			err = contract.Error(ports.ErrInvalidEvidence, &p.Task.ID)
			break
		}
		ctl := parent.Control{Fence: cmd.Target, Command: cmd.ID, Kind: cmd.Kind, Actor: cmd.Principal, Resolution: args.Commit, Note: []byte(args.Evidence),
			ChecksOnly: args.ChecksOnly, OccurrenceID: args.Occurrence, Origin: args.Origin, Automatic: args.Automatic}
		if cmd.Kind == ports.CommandAccept {
			ctl.Acceptance = &ports.AcceptanceBinding{ProductID: args.Product, RunID: args.Run, Generation: args.Generation, InputSHA256: args.Input}
		}
		err = s.Engine.ControlLeased(withParentCommand(ctx, cmd.ID), l, ctl)
		details := map[string]any{"parent_task_id": p.Task.ID, "operation": cmd.Kind}
		if err == nil && cmd.Kind == ports.CommandAccept {
			current, readErr := s.Authority.Parent(ctx, p.Task.ID)
			if readErr != nil {
				return readErr
			}
			member := decisionMemberByName(current, cmd.Target.ChildName)
			if decision, ok := parent.ReadMemberDecision(member, task.MemberDecision(member.Task.ID, *ctl.Acceptance).ID); ok {
				details["decision"] = decision
			}
		}
		result = details
	case ports.CommandAnswer, ports.CommandRecover:
		result, err = s.member(ctx, l, p, cmd)
	default:
		err = contract.Error(ports.ErrTaskControlUnsupported, &p.Task.ID)
	}
	cmd.State = ports.CommandAcknowledged
	if err != nil {
		cmd.State = ports.CommandFailed
		if mayBeUnknown(err) {
			cmd.State = ports.ParentCommandUnknown
		}
		cmd.Result, err = failureReceipt(errorCode(err))
	} else {
		data, encodeErr := canonicalStruct(result)
		if encodeErr != nil {
			return encodeErr
		}
		cmd.Result, err = contract.Encode(map[string]any{"schema_version": ports.EnvelopeVersion, "ok": true, "data": data, "error": nil})
	}
	if err != nil {
		return err
	}
	// A resume may clear STOP and advance the parent control epoch. Its
	// durable DAG marker allows the same command to settle after a lost reply.
	current, err := s.Authority.Parent(ctx, l.TaskID)
	if err != nil {
		return err
	}
	f := ports.ParentFence{ParentID: l.TaskID, Owner: l.Owner, Fence: l.Epoch, ControlEpoch: current.Epoch}
	return s.Authority.SettleParentCommand(ctx, f, cmd)
}

func mayBeUnknown(err error) bool {
	switch errorCode(err) {
	case ports.ErrNodeUnavailable, ports.ErrNodeTimeout, ports.ErrNodeProtocolError, ports.ErrNodeIdentityMismatch,
		ports.ErrClusterUnavailable, ports.ErrExecutionUnknown, ports.ErrRequestUnresolved, ports.ErrLeaseLost, ports.ErrBusy, ports.ErrInternal,
		ports.ErrUnsupportedVersion:
		return true
	}
	return false
}

func (s *ParentScheduler) member(ctx context.Context, l ports.TaskLease, p ports.ParentSnapshot, cmd ports.ParentCommand) (any, error) {
	ex, err := parent.Execution(p, cmd.Target.ChildName, &l)
	if err != nil {
		return nil, err
	}
	f := ex.Control
	manifest := f.ManifestSHA
	if manifest == nil {
		n := contract.SHA256([]byte("null"))
		manifest = &n
	}
	reconcile := cmd.State != ports.CommandPending
	epochMatches := f.ControlEpoch == cmd.Target.ControlEpoch || reconcile && f.ControlEpoch > cmd.Target.ControlEpoch
	if !epochMatches || f.Generation != cmd.Target.Generation || !record.Equal(f.RunID, cmd.Target.RunID) ||
		!record.Equal(manifest, cmd.Target.ManifestSHA) {
		return nil, contract.Error(ports.ErrStaleRequest, &p.Task.ID)
	}
	_, node, err := s.Backend.placement(ctx, ex, false)
	if err != nil {
		return nil, err
	}
	c, cancel, err := s.Backend.callContext(ctx, ex)
	if err != nil {
		return nil, err
	}
	defer cancel()
	var receipt ports.ControlReceipt
	if reconcile {
		reconciler, ok := s.Backend.Nodes.(MemberCommandReconciler)
		if !ok {
			return nil, contract.Error(ports.ErrRequestUnresolved, &p.Task.ID)
		}
		receipt, err = reconciler.ReconcileMemberControl(c, node, f, cmd.ID, cmd.Kind)
	} else if cmd.Kind == ports.CommandAnswer {
		receipt, err = s.Backend.Nodes.AnswerChild(c, node, f, cmd.ID)
	} else {
		receipt, err = s.Backend.Nodes.RecoverChild(c, node, f, cmd.ID)
	}
	if err != nil {
		if reconcile && (ports.Is(err, ports.ErrBindingChanged) || ports.Is(err, ports.ErrInvalidEvidence) || ports.Is(err, ports.ErrNotFound)) {
			return nil, contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
		}
		return nil, err
	}
	if receipt.Task.ID != ex.Child.Task.ID || !matchesMemberControlRun(receipt, f, cmd.Kind, cmd.Arguments) {
		return nil, contract.Error(ports.ErrRequestUnresolved, &p.Task.ID)
	}
	switch receipt.State {
	case ports.EffectApplied:
		return receipt, nil
	case ports.EffectNotIssued, ports.EffectRejected:
		return nil, contract.Error(ports.ErrDecisionConflict, &ex.Child.Task.ID)
	default:
		return nil, contract.Error(ports.ErrRequestUnresolved, &ex.Child.Task.ID)
	}
}
