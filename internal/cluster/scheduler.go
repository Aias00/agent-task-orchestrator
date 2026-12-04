// Package cluster coordinates frozen task placements across execution nodes.
package cluster

import (
	"context"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func errorCode(err error) ports.ErrorCode {
	var api *ports.APIError
	if errors.As(err, &api) {
		return api.Code
	}
	return ports.ErrInternal
}

type Scheduler struct {
	Authority      ports.ClusterAuthorityTx
	Nodes          ports.NodeRPC
	Owner          ports.OwnerID
	LeaseDuration  time.Duration
	RPCTimeout     time.Duration
	Parents        *ParentScheduler
	HostCheckGrant checkGrant
}

// Tick claims one standalone task. Unknown commands are handled exclusively
// by reconciliation. The PG command state is durable before any RPC write.
func (s *Scheduler) Tick(ctx context.Context) (bool, error) {
	if s.Owner == "" || s.RPCTimeout <= 0 || s.LeaseDuration <= s.RPCTimeout {
		return false, contract.Error(ports.ErrUsage, nil)
	}
	l, err := s.Authority.ClaimTask(ctx, s.Owner, s.LeaseDuration)
	if err != nil || l == nil {
		return false, err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.RPCTimeout)
		defer cancel()
		_ = s.Authority.ReleaseLease(c, *l)
	}()
	t, err := s.Authority.FenceTask(ctx, *l, nil)
	if err != nil {
		return true, err
	}
	if inventory, ok := s.Authority.(interface {
		CheckNodeProtocol(context.Context, ports.NodeBinding) error
	}); ok {
		if err = inventory.CheckNodeProtocol(ctx, t.Placement.Node); err != nil {
			fault := errorCode(err)
			return true, s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Fault: &fault})
		}
	}
	command, err := s.Authority.PendingCommand(ctx, l.TaskID)
	if err != nil {
		return true, err
	}
	if command != nil && command.Kind == ports.CommandStop && command.State == ports.CommandPending {
		return true, s.dispatch(ctx, *l, t, *command)
	}
	c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
	snapshot, err := s.Nodes.Reconcile(c, t.Placement.Node, *l)
	cancel()
	if err != nil {
		fault := errorCode(err)
		return true, s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Fault: &fault})
	}
	if snapshot.Task.Task.ID != t.Placement.LocalTaskID && snapshot.Task.Task.ID != t.Task.ID {
		return true, contract.Error(ports.ErrNodeIdentityMismatch, &l.TaskID)
	}
	if err = s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Snapshot: &snapshot}); err != nil {
		return true, err
	}
	handoffPending := snapshot.Task.Blocker != nil && *snapshot.Task.Blocker == ports.ErrHostCheckHandoffPending
	handoffLaunching := snapshot.Execution.HostCheck != nil && snapshot.Execution.HostCheck.State == ports.HostHandoffContinued &&
		snapshot.Run != nil && snapshot.Run.State == ports.RunLaunching && snapshot.Run.Launch == nil && snapshot.Run.Executor == nil
	if command == nil && t.Desired == "run" && (handoffPending || handoffLaunching) {
		c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
		defer cancel()
		return true, s.advanceStandaloneHostCheck(c, t, *l)
	}
	command, err = s.Authority.PendingCommand(ctx, l.TaskID)
	if err != nil || command == nil || command.State != ports.CommandPending {
		return true, err
	}
	if command.Kind.LaunchesStandalone() && snapshot.Execution.Policy != ports.ObserverOnly {
		fault := ports.ErrRuntimeHandoverIncompatible
		return true, s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Fault: &fault})
	}
	renewed, err := s.Authority.RenewTask(ctx, *l, s.LeaseDuration)
	if err != nil {
		return true, err
	}
	*l = renewed
	return true, s.dispatch(ctx, *l, t, *command)
}

func (s *Scheduler) dispatch(ctx context.Context, l ports.TaskLease, t ports.ClusterTask, cmd ports.CommandRecord) error {
	cmd.State = ports.CommandUnknown
	if err := s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: l, Command: &cmd}); err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
	out, err := s.Nodes.Apply(c, t.Placement.Node, ports.LeaseCommand{Lease: l, Command: cmd.ID, Node: t.Placement.Node, Version: cmd.Version})
	cancel()
	if err != nil {
		if cmd.Kind.StandaloneMaintenance() || cmd.Kind == ports.CommandAnswer || cmd.Kind == ports.CommandAccept {
			pending, readErr := s.Authority.PendingCommand(ctx, l.TaskID)
			if readErr != nil {
				return readErr
			}
			if pending == nil || pending.ID != cmd.ID {
				// A lost reply can follow a committed node settlement.
				return nil
			}
		}
		fault := errorCode(err)
		return s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: l, Fault: &fault})
	}
	if out.ID != cmd.ID || out.TaskID != cmd.TaskID || out.Version != cmd.Version || out.Digest != cmd.Digest || out.Kind != cmd.Kind ||
		(out.State != ports.CommandAcknowledged && out.State != ports.CommandFailed) {
		return contract.Error(ports.ErrNodeProtocolError, &l.TaskID)
	}
	// The node has already settled the command with its local observation.
	// Reapplying a command-only settlement would discard the observed status.
	return nil
}

func (s *Scheduler) Run(ctx context.Context, interval time.Duration, onError func(error)) error {
	if interval <= 0 || onError == nil {
		return contract.Error(ports.ErrUsage, nil)
	}
	observer, stopObserver := context.WithCancel(ctx)
	observerDone := make(chan struct{})
	go func() {
		defer close(observerDone)
		s.runLifecycle(observer, interval)
	}()
	defer func() {
		stopObserver()
		<-observerDone
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if s.Parents != nil {
				if _, err := s.Parents.Tick(ctx); err != nil && ctx.Err() == nil {
					onError(err)
				}
			}
			if _, err := s.Tick(ctx); err != nil && ctx.Err() == nil {
				onError(err)
			}
			timer.Reset(interval)
		}
	}
}
