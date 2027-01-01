// Package cluster coordinates frozen task placements across execution nodes.
package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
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
// by reconciliation. The command state is durable before any RPC write.
func (s *Scheduler) Tick(ctx context.Context) (worked bool, err error) {
	return s.tick(ctx, s.Authority.ClaimTask)
}

// TickTask is used by the short-lived embedded scheduler. Each private
// process owns the wait for one reservation and uses the usual lease fences.
func (s *Scheduler) TickTask(ctx context.Context, id ports.TaskID) (bool, error) {
	store, ok := s.Authority.(interface {
		ClaimTaskByID(context.Context, ports.TaskID, ports.OwnerID, time.Duration) (*ports.TaskLease, error)
	})
	if !ok || id == "" {
		return false, contract.Error(ports.ErrUsage, nil)
	}
	return s.tick(ctx, func(ctx context.Context, owner ports.OwnerID, duration time.Duration) (*ports.TaskLease, error) {
		return store.ClaimTaskByID(ctx, id, owner, duration)
	})
}

func (s *Scheduler) tick(ctx context.Context, claim func(context.Context, ports.OwnerID, time.Duration) (*ports.TaskLease, error)) (worked bool, err error) {
	if s.Owner == "" || s.RPCTimeout <= 0 || s.LeaseDuration <= s.RPCTimeout {
		return false, contract.Error(ports.ErrUsage, nil)
	}
	l, err := claim(ctx, s.Owner, s.LeaseDuration)
	if err != nil || l == nil {
		return false, err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.RPCTimeout)
		defer cancel()
		if releaseErr := s.Authority.ReleaseLease(c, *l); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release lease for task %s: %w", l.TaskID, releaseErr))
		}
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
	reconcileStart := time.Now()
	c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
	reconcile := s.Nodes.Reconcile
	if t.Successor {
		rpc, ok := s.Nodes.(successorExecutionRPC)
		if !ok {
			cancel()
			return true, contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
		}
		reconcile = rpc.ReconcileSuccessor
	}
	snapshot, err := reconcile(c, t.Placement.Node, *l)
	cancel()
	if err != nil {
		fault := errorCode(err)
		return true, s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Fault: &fault})
	}
	if snapshot.Task.Task.ID != t.Placement.LocalTaskID && snapshot.Task.Task.ID != t.Task.ID {
		return true, contract.Error(ports.ErrNodeIdentityMismatch, &l.TaskID)
	}
	handoffPending := snapshot.Task.Blocker != nil && *snapshot.Task.Blocker == ports.ErrHostCheckHandoffPending
	if handoffPending && snapshot.Run != nil {
		binding := snapshot.Run.Binding
		fields, err := record.Decode[record.Object](string(snapshot.Document))
		if err != nil || fields == nil {
			return true, contract.Error(ports.ErrInvalidEvidence, &l.TaskID)
		}
		if err = fields.Set(hostCheckRunField, standaloneCheckRun{Run: binding.RunID, Generation: binding.Task.Generation,
			ControlEpoch: binding.Task.ControlEpoch}); err != nil {
			return true, err
		}
		snapshot.Document, err = json.Marshal(fields)
		if err != nil {
			return true, err
		}
	}
	if err = s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *l, Snapshot: &snapshot}); err != nil {
		return true, err
	}
	handoffLaunching := snapshot.Execution.HostCheck != nil && snapshot.Execution.HostCheck.State == ports.HostHandoffContinued &&
		snapshot.Run != nil && snapshot.Run.State == ports.RunLaunching && snapshot.Run.Launch == nil && snapshot.Run.Executor == nil
	if command == nil && t.Desired == "run" && (handoffPending || handoffLaunching) {
		if s.LeaseDuration-time.Since(reconcileStart) <= s.RPCTimeout {
			renewed, err := s.Authority.RenewTask(ctx, *l, s.LeaseDuration)
			if err != nil {
				return true, err
			}
			*l = renewed
		}
		c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
		out, err := s.advanceStandaloneHostCheck(c, t, *l, snapshot)
		cancel()
		if out.Recovery != "" && handoffPending && snapshot.Run != nil && out.Key.Run == snapshot.Run.Binding.RunID {
			return true, s.settleHostCheckRecovery(ctx, *l, snapshot, out.Key, out.Recovery)
		}
		return true, err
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
	// A denied dispatch also settles the checkpoint. Preserve the fresh
	// questions and run evidence observed under this lease.
	t.Snapshot = &snapshot
	return true, s.dispatch(ctx, *l, t, *command)
}

func (s *Scheduler) dispatch(ctx context.Context, l ports.TaskLease, t ports.ClusterTask, cmd ports.CommandRecord) error {
	apply := s.Nodes.Apply
	if t.Successor && cmd.Kind.LaunchesStandalone() {
		rpc, ok := s.Nodes.(successorExecutionRPC)
		if !ok {
			return contract.Error(ports.ErrUnsupportedCapability, &t.Task.ID)
		}
		apply = rpc.ApplySuccessor
	}
	cmd.State = ports.CommandUnknown
	if err := s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: l, Command: &cmd}); err != nil {
		if record.Is(err, ports.ErrForbidden) && record.RequiresDecisionGrant(cmd.Kind) {
			// The pending-to-unknown transition was refused under the command
			// lock. No node call has been made, so this is a definitive failure.
			cmd.State = ports.CommandFailed
			cmd.Result, err = record.DeniedCommandResult()
			if err != nil {
				return err
			}
			return s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: l, Command: &cmd, Snapshot: t.Snapshot})
		}
		// Admission is serialized with marking dispatch unknown. During a
		// drain the original queued identity is still visible for STOP and replay.
		if cmd.Kind.LaunchesStandalone() && errorCode(err) == ports.ErrRuntimeDraining {
			return nil
		}
		return err
	}
	c, cancel := context.WithTimeout(ctx, s.RPCTimeout)
	out, err := apply(c, t.Placement.Node, ports.LeaseCommand{Lease: l, Command: cmd.ID, Node: t.Placement.Node, Version: cmd.Version})
	cancel()
	if err != nil {
		if !cmd.Kind.LaunchesStandalone() {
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
	// Do not put a remote workflow's reconciliation timeout on the
	// critical path of an unrelated standalone dispatch. Each cursor has
	// exactly one driver. The authority still arbitrates shared slots.
	var workers sync.WaitGroup
	workers.Go(func() { s.runLifecycle(ctx, interval) })
	var report sync.Mutex
	poll := func(tick func(context.Context) (bool, error)) {
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				worked, err := tick(ctx)
				if err != nil && ctx.Err() == nil {
					report.Lock()
					onError(err)
					report.Unlock()
				}
				if worked && err == nil {
					timer.Reset(0)
				} else {
					timer.Reset(interval)
				}
			}
		}
	}
	if s.Parents != nil {
		workers.Go(func() { poll(s.Parents.Tick) })
	}
	// A disconnected peer can consume its entire RPC timeout. On a
	// mixed host, keep the in-process queue independently claimable.
	rpc, mixed := s.Nodes.(RPCClient)
	sites, scoped := s.Authority.(interface {
		ClaimSiteTask(context.Context, ports.NodeID, bool, ports.OwnerID, time.Duration) (*ports.TaskLease, error)
	})
	if mixed && rpc.Local != nil && scoped {
		lane := func(local bool) {
			poll(func(ctx context.Context) (bool, error) {
				return s.tick(ctx, func(c context.Context, owner ports.OwnerID, d time.Duration) (*ports.TaskLease, error) {
					return sites.ClaimSiteTask(c, rpc.Local.Binding.Node, local, owner, d)
				})
			})
		}
		workers.Go(func() { lane(false) })
		lane(true)
	} else {
		poll(s.Tick)
	}
	workers.Wait()
	return ctx.Err()
}

func (s *Scheduler) settleHostCheckRecovery(ctx context.Context, lease ports.TaskLease, snapshot ports.StatusView, key hostCheckKey, cause ports.ErrorCode) error {
	snapshot, err := hostCheckRecoveryStatus(snapshot, key, cause)
	if err != nil {
		return err
	}
	return s.Authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: lease, Snapshot: &snapshot, Fault: snapshot.Task.Blocker})
}

func hostCheckRecoveryStatus(snapshot ports.StatusView, key hostCheckKey, cause ports.ErrorCode) (ports.StatusView, error) {
	fields, err := record.Decode[record.Object](string(snapshot.Document))
	if err != nil || fields == nil {
		return snapshot, contract.Error(ports.ErrInvalidEvidence, &key.Task)
	}
	reason := ports.ErrExecutionUnknown
	snapshot.Task.State, snapshot.Task.Blocker = "blocked", &reason
	snapshot.Execution.HostCheck = nil
	guidance := hostCheckRecoveryGuidance(key, cause)
	snapshot.HostCheckHandoff = guidance
	if snapshot.Run != nil {
		run := *snapshot.Run
		run.Reason = &reason
		snapshot.Run = &run
	}
	delete(fields, "host_check_handoff")
	delete(fields, hostCheckRunField)
	if err = fields.Set("status", snapshot.Task.State); err != nil {
		return snapshot, err
	}
	if err = fields.Set("reason", reason); err != nil {
		return snapshot, err
	}
	if err = fields.Set("next_step", guidance.Next); err != nil {
		return snapshot, err
	}
	if err = fields.Set("host_check_guidance", guidance); err != nil {
		return snapshot, err
	}
	snapshot.Document, err = json.Marshal(fields)
	return snapshot, err
}
