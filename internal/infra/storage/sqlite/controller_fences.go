package sqlite

import (
	"context"
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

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
		// Unknown effects survive a newer STOP. The node may inspect the
		// original journal identity, but launch still requires current inputs
		// and the exact control version in WithTaskCommandInputs.
		if c.State == ports.CommandUnknown && t.Desired == "stop" && c.Version < t.Version && (c.Kind.LaunchesStandalone() || c.Kind == ports.CommandRecover || c.Kind == ports.CommandStop) {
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
	return s.transaction(ctx, true, func(tx controllerTx) error {
		t, err := s.fence(tx, l.Lease, &l.Node)
		if err != nil {
			return err
		}
		cmd, err := tx.command(t.Task.ID, l.Command)
		if err != nil {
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
			return fn(ctx, t.ClusterTask, cmd, nil)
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
		inputs, err := s.inputs(tx, t.Task.ID)
		if err != nil {
			return err
		}
		return fn(ctx, t.ClusterTask, cmd, inputs)
	})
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
