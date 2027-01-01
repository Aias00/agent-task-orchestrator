package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Controller) requireCommandGrant(tx controllerTx, actor ports.PrincipalID, kind ports.CommandKind, node ports.NodeID, repo ports.RepoAlias) error {
	if s.embedded != "" {
		return s.requireSiteCommand(tx, actor, node, repo, kind)
	}
	if err := record.PolicyPrincipal(tx.policy, actor).CheckCommand(kind); err != nil {
		return err
	}
	return s.requireWorkflowGrant(tx, actor, node, repo)
}

func (s *Controller) checkTaskCommand(tx controllerTx, t ports.ClusterTask, cmd ports.CommandRecord) error {
	if cmd.Kind.LaunchesStandalone() || cmd.Kind == ports.CommandLand {
		if err := s.requireTaskExecution(tx, t); err != nil {
			return err
		}
	}
	if record.RequiresDecisionGrant(cmd.Kind) {
		return s.requireCommandGrant(tx, cmd.Principal, cmd.Kind, t.Placement.Node.Node, t.Placement.Repo)
	}
	return nil
}

func verifyMaintenanceNode(cmd ports.CommandRecord, node ports.NodeBinding) error {
	if !cmd.Kind.StandaloneMaintenance() {
		return nil
	}
	var args struct {
		Instance ports.InstanceID `json:"_instance_id"`
	}
	if json.Unmarshal(cmd.Payload, &args) != nil || args.Instance != node.Instance {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Controller) checkLanding(tx controllerTx, cmd ports.CommandRecord) error {
	var bound struct {
		Revision *ports.Revision `json:"_input_revision"`
		Digest   ports.SHA256    `json:"_input_sha256"`
	}
	if json.Unmarshal(cmd.Payload, &bound) != nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	input, err := s.inputVersion(tx, cmd.TaskID)
	if err != nil {
		return err
	}
	if bound.Revision == nil {
		if input.Revision == 0 && bound.Digest == "" {
			return nil // An older landing command with an empty prefix.
		}
	} else if *bound.Revision == input.Revision && bound.Digest == input.Digest {
		return nil
	}
	return record.Error(ports.ErrInputPending)
}

func (s *Controller) WithTaskCommandFence(ctx context.Context, l ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	if fn == nil || l.Command == "" || l.Version < 1 {
		return record.Error(ports.ErrUsage)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		t, e := s.fence(tx, l.Lease, &l.Node)
		if e != nil {
			return e
		}
		c, e := tx.command(t.Task.ID, l.Command)
		if e != nil {
			return e
		}
		replayableFailure := c.State == ports.CommandFailed && c.Kind.StandaloneMaintenance()
		if c.Version != l.Version || (c.State != ports.CommandPending && c.State != ports.CommandUnknown && c.State != ports.CommandAcknowledged && !replayableFailure) {
			return record.Error(ports.ErrLeaseLost)
		}
		if e = verifyMaintenanceNode(c, l.Node); e != nil {
			return e
		}
		if l.Prepare {
			if e = s.checkTaskCommand(tx, t.ClusterTask, c); e != nil {
				return e
			}
		}
		if record.NeedsStopReconciliation(t.ClusterTask, c) {
			return fn(ctx, t.ClusterTask, c)
		}
		switch c.Kind {
		case ports.CommandSubmit, ports.CommandResume:
			if t.Desired != "run" || t.Version != c.Version || !t.Placement.Reserved {
				return record.Error(ports.ErrStopped)
			}
		case ports.CommandStop:
			if t.Desired != "stop" || t.Version != c.Version {
				return record.Error(ports.ErrLeaseLost)
			}
		}
		return fn(ctx, t.ClusterTask, c)
	})
}

func (s *Controller) WithTaskCommandInputs(ctx context.Context, l ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	if fn == nil || l.Command == "" || l.Version < 1 {
		return record.Error(ports.ErrUsage)
	}
	verify := func(tx controllerTx, use func(ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
		t, err := s.fence(tx, l.Lease, &l.Node)
		if err != nil {
			return err
		}
		cmd, err := tx.command(t.Task.ID, l.Command)
		if err != nil {
			return err
		}
		if err := s.checkTaskCommand(tx, t.ClusterTask, cmd); err != nil {
			return err
		}
		if cmd.Kind == ports.CommandLand {
			if cmd.State != ports.CommandUnknown || cmd.Version != l.Version || t.Version != l.Version {
				return record.Error(ports.ErrStaleRequest)
			}
			if err := verifyMaintenanceNode(cmd, l.Node); err != nil {
				return err
			}
			if err := s.checkLanding(tx, cmd); err != nil {
				return err
			}
			return use(t.ClusterTask, cmd, nil)
		}
		if t.Desired != "run" || !t.Placement.Reserved {
			return record.Error(ports.ErrStopped)
		}
		if cmd.Version != l.Version || t.Version != l.Version || (cmd.State != ports.CommandPending && cmd.State != ports.CommandUnknown) ||
			!cmd.Kind.LaunchesStandalone() {
			return record.Error(ports.ErrLeaseLost)
		}
		if err := verifyMaintenanceNode(cmd, l.Node); err != nil {
			return err
		}
		if err := tx.requireAdmission(); err != nil {
			return err
		}
		// Recheck the dependency inside the same launch fence as the input
		// prefix, so a stop or a changed predecessor cannot slip past a claim.
		if cmd.Kind == ports.CommandSubmit && t.QueuedVersion != "" {
			reason, e := s.waitReason(tx, t)
			if e != nil {
				return e
			}
			if reason != "" {
				return record.Error(ports.ErrBusy)
			}
		}
		inputs, err := s.inputs(tx, t.Task.ID)
		if err != nil {
			return err
		}
		return use(t.ClusterTask, cmd, inputs)
	}
	if s.embedded == "" || l.Node.Node != s.embedded || s.db == nil {
		return s.transaction(ctx, true, func(tx controllerTx) error {
			return verify(tx, func(t ports.ClusterTask, c ports.CommandRecord, inputs []ports.InputRecord) error {
				return fn(ctx, t, c, inputs)
			})
		})
	}
	// The local launch broker must durably acknowledge budget preparation
	// before releasing the executor. Recheck the full fence and input prefix
	// after that commit, while the executor is still waiting on its pipe.
	policy := s.policy()
	var current ports.ClusterTask
	var command ports.CommandRecord
	var prefix []ports.InputRecord
	fence := &launchBudgetFence{db: s.db}
	fence.verify = func(raw *sql.Tx) error {
		if err := s.checkDigest(ctx, raw, policy.digest); err != nil {
			return err
		}
		return verify(controllerTx{raw, ctx, policy.document}, func(t ports.ClusterTask, c ports.CommandRecord, inputs []ports.InputRecord) error {
			if command.ID != "" && (!reflect.DeepEqual(prefix, inputs) || !reflect.DeepEqual(command, c) || !reflect.DeepEqual(current, t)) {
				return record.Error(ports.ErrStaleRequest)
			}
			current, command, prefix = t, c, inputs
			return nil
		})
	}
	defer fence.close()
	if err := fence.acquire(ctx); err != nil {
		return err
	}
	call := ctx
	if current.Successor && command.Kind.LaunchesStandalone() {
		call = context.WithValue(ctx, launchBudgetKey{}, fence)
	}
	if err := fn(call, current, command, prefix); err != nil {
		return err
	}
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return err
	}
	return mapError(fence.tx.Commit())
}

func (s *Controller) WithStandaloneInputs(ctx context.Context, l ports.TaskLease, node ports.NodeBinding, fn func(context.Context, ports.ClusterTask, []ports.InputRecord) error) error {
	if fn == nil {
		return record.Error(ports.ErrUsage)
	}
	return s.transaction(ctx, true, func(tx controllerTx) error {
		t, err := s.fence(tx, l, &node)
		if err != nil {
			return err
		}
		inputs, err := s.inputs(tx, t.Task.ID)
		if err != nil {
			return err
		}
		return fn(ctx, t.ClusterTask, inputs)
	})
}
