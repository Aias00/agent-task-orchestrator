package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

// WithTaskCommandInputs authorizes a fresh local launch or landing.
// Receipt-only recovery uses the command fence.
func (s *Store) WithTaskCommandInputs(ctx context.Context, l ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	if fn == nil || l.Command == "" || l.Version < 1 {
		return record.Error(ports.ErrUsage)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, err := s.lockInputTask(ctx, tx, l.Lease, l.Node)
		if err != nil {
			return err
		}
		cmd, err := scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE task_id=$1 AND command_id=$2 FOR UPDATE", t.Task.ID, l.Command))
		if err != nil {
			return err
		}
		if err := s.checkTaskCommand(ctx, tx, t, cmd); err != nil {
			return err
		}
		if cmd.Kind == ports.CommandLand {
			if cmd.State != ports.CommandUnknown || cmd.Version != l.Version || t.Version != l.Version {
				return record.Error(ports.ErrStaleRequest)
			}
			if err := verifyMaintenanceNode(cmd, l.Node); err != nil {
				return err
			}
			if err := s.checkLandingInputVersion(ctx, tx, cmd); err != nil {
				return err
			}
			return fn(ctx, t, cmd, nil)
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
		if err := requireAdmission(ctx, tx); err != nil {
			return err
		}
		inputs, err := s.lockedInputPrefix(ctx, tx, t.Task.ID)
		if err != nil {
			return err
		}
		return fn(ctx, t, cmd, inputs)
	})
}

func (s *Store) checkLandingInputVersion(ctx context.Context, tx pgx.Tx, cmd ports.CommandRecord) error {
	var bound struct {
		Revision *ports.Revision `json:"_input_revision"`
		Digest   ports.SHA256    `json:"_input_sha256"`
	}
	if json.Unmarshal(cmd.Payload, &bound) != nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	input, err := s.inputPrefixVersion(ctx, tx, cmd.TaskID)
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

// WithStandaloneInputs exposes the current prefix and desired state for
// local input synchronization. A stopped task may copy inputs and revoke a
// grant. A running task needs a reservation to grant live delivery.
func (s *Store) WithStandaloneInputs(ctx context.Context, l ports.TaskLease, node ports.NodeBinding, fn func(context.Context, ports.ClusterTask, []ports.InputRecord) error) error {
	if fn == nil {
		return record.Error(ports.ErrUsage)
	}
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, err := s.lockInputTask(ctx, tx, l, node)
		if err != nil {
			return err
		}
		inputs, err := s.lockedInputPrefix(ctx, tx, t.Task.ID)
		if err != nil {
			return err
		}
		return fn(ctx, t, inputs)
	})
}

func (s *Store) lockInputTask(ctx context.Context, tx pgx.Tx, l ports.TaskLease, node ports.NodeBinding) (ports.ClusterTask, error) {
	if err := s.pinTaskNode(ctx, tx, node); err != nil {
		return ports.ClusterTask{}, err
	}
	t, err := s.fence(ctx, tx, l, &node)
	if err != nil {
		return ports.ClusterTask{}, err
	}
	if t.Version < 1 || (t.Desired != "run" && t.Desired != "stop") || t.Placement.LocalTaskID == "" ||
		t.Placement.Repo == "" || t.Spec.Repo != t.Task.Repository || t.Task.Repository.Root == "" || t.Task.Repository.Key == "" {
		return ports.ClusterTask{}, record.Error(ports.ErrBindingChanged)
	}
	return t.ClusterTask, nil
}

func (s *Store) pinTaskNode(ctx context.Context, tx pgx.Tx, node ports.NodeBinding) error {
	if node.Cluster != s.Cluster || node.Node == "" || node.Instance == "" {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	// Node before task, matching submit/resume admission. SHARE pins both
	// instance_id and the repository binding while allowing other fences.
	var instance *ports.InstanceID
	err := tx.QueryRow(ctx, "SELECT instance_id FROM ato_cluster.nodes WHERE node_id=$1 FOR SHARE", node.Node).Scan(&instance)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (instance == nil || *instance != node.Instance) {
		return record.Error(ports.ErrNodeIdentityMismatch)
	}
	return err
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

func (s *Store) lockedInputPrefix(ctx context.Context, tx pgx.Tx, id ports.TaskID) ([]ports.InputRecord, error) {
	// AppendClusterInput acquires the task row lock before changing this
	// prefix. Under READ COMMITTED this read sees all preceding appends.
	rows, err := tx.Query(ctx, "SELECT revision,record FROM ato_cluster.task_inputs WHERE task_id=$1 ORDER BY revision", id)
	if err != nil {
		return nil, err
	}
	var expected ports.Revision
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.InputRecord, error) {
		var rev ports.Revision
		var doc string
		if err := row.Scan(&rev, &doc); err != nil {
			return ports.InputRecord{}, err
		}
		expected++
		if rev != expected {
			return ports.InputRecord{}, record.Error(ports.ErrBindingChanged)
		}
		input, err := record.DecodeInput(doc)
		if err != nil {
			return input, err
		}
		return input, record.VerifyInput(s.Codec, input, id, rev)
	})
}
