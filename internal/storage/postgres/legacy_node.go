package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

// BoundNodeCommand resolves the legacy wire's missing command version from
// the current node and lease. Apply independently rechecks the entire fence.
func (s *Store) BoundNodeCommand(ctx context.Context, lease ports.TaskLease, node ports.NodeBinding, id ports.CommandID) (command ports.CommandRecord, err error) {
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		t, err := s.fence(ctx, tx, lease, &node)
		if err != nil {
			return err
		}
		command, err = scanCommand(tx.QueryRow(ctx, "SELECT "+commandFields+" FROM ato_cluster.commands WHERE task_id=$1 AND command_id=$2", t.Task.ID, id))
		return err
	})
	return
}

// LegacyParentMember resolves wire v1's missing task, generation, run and
// manifest fields from PostgreSQL. Query cannot borrow an execution lease.
func (s *Store) LegacyParentMember(ctx context.Context, node ports.NodeBinding, id ports.TaskID, name string, control *ports.ParentFence, op, source string) (out ports.ParentSnapshot, err error) {
	err = s.tx(ctx, control == nil, true, func(tx pgx.Tx) error {
		p, err := s.parent(ctx, tx, id, control != nil)
		if err != nil {
			return err
		}
		ch, err := p.Child(name)
		if err != nil {
			return err
		}
		siteMember := name
		integration := op == "workflow_integrate" || op == "workflow_resolve" ||
			(op == "workflow_bundle_receive" || op == "workflow_bundle_publish" || op == "workflow_bundle_status") && source != "__integration__"
		if op == "workflow_bundle_read" {
			if source == "__integration__" {
				integration = true
			} else {
				siteMember = source
			}
		}
		assigned, err := parentPlacement(p, siteMember, integration)
		if err != nil || assigned != node.Node {
			return record.Error(ports.ErrNotFound)
		}
		if err := s.verifyParentNode(ctx, tx, p, siteMember, node); err != nil {
			return err
		}
		if err := requireParentOwner(ctx, tx, p, node); err != nil {
			return err
		}
		if control != nil {
			control.Generation, control.RunID = ch.Generation, ch.RunID
			if ch.Manifest != nil {
				canonical, err := s.Codec.CanonicalJSON(ch.Manifest.Document)
				if err != nil {
					return err
				}
				digest := record.Digest(canonical)
				control.ManifestSHA = &digest
			}
			if _, err := s.parentFence(ctx, tx, *control, (op == "workflow_stop" || op == "workflow_recover" || op == "workflow_answer")); err != nil {
				return err
			}
			if op == "workflow_submit" || op == "workflow_resume" || op == "workflow_integrate" || op == "workflow_bundle_receive" || op == "workflow_bundle_publish" {
				if err := requireParentLaunchSlot(ctx, tx, p.Task.ID, name, node.Node); err != nil {
					return err
				}
			}
		}
		out = p.ParentSnapshot
		return nil
	})
	return
}

func requireParentOwner(ctx context.Context, tx pgx.Tx, p clusterParent, node ports.NodeBinding) error {
	return requireParentGrant(ctx, tx, p.Task.Owner, node.Node, p.Task.Repository.Alias, "control")
}

func requireParentGrant(ctx context.Context, tx pgx.Tx, principal ports.PrincipalID, node ports.NodeID, repo ports.RepoAlias, scope string) error {
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(
		(policy->'principals'->$1::text->'scopes') ? $4::text AND
		(policy->'principals'->$1::text->'grants'->$2::text) ? $3::text, false)
		FROM ato_cluster.meta WHERE singleton`, principal, node, repo, scope).Scan(&allowed)
	if err == nil && !allowed {
		return record.Error(ports.ErrForbidden)
	}
	return err
}

func requireParentLaunchSlot(ctx context.Context, tx pgx.Tx, id ports.TaskID, name string, node ports.NodeID) error {
	if err := requireAdmission(ctx, tx); err != nil {
		return err
	}
	var reserved bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.workflow_slots
		WHERE workflow_id=$1 AND name=$2 AND node_id=$3)`, id, name, node).Scan(&reserved)
	if err == nil && !reserved {
		return record.Error(ports.ErrNodeCapacity)
	}
	return err
}

// LegacyParentCommand checks the current actor grant on the specific node
// before the legacy adapter passes the durable command ID to the journal.
func (s *Store) LegacyParentCommand(ctx context.Context, node ports.NodeBinding, f ports.ParentFence, id ports.CommandID, kind ports.CommandKind) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, err := s.parentFence(ctx, tx, f, kind == ports.CommandRecover || kind == ports.CommandAnswer)
		if err != nil {
			return err
		}
		if err := s.verifyParentNode(ctx, tx, p, f.ChildName, node); err != nil {
			return err
		}
		cmd, err := scanParentCommand(tx.QueryRow(ctx, "SELECT "+parentCommandFields+
			" FROM ato_cluster.workflow_commands WHERE workflow_id=$1 AND id=$2", f.ParentID, id))
		if err != nil {
			return err
		}
		if cmd.Kind != kind || cmd.State != ports.CommandExecuting || cmd.Target.ChildName != f.ChildName ||
			cmd.Target.ControlEpoch != f.ControlEpoch || cmd.Target.Generation != f.Generation || !record.Equal(cmd.Target.RunID, f.RunID) {
			return record.Error(ports.ErrStaleRequest)
		}
		if kind == ports.CommandResolve && cmd.Principal != p.Task.Owner {
			return record.Error(ports.ErrForbidden)
		}
		scope := "human"
		if kind == ports.CommandResolve {
			scope = "control"
		}
		return requireParentGrant(ctx, tx, cmd.Principal, node.Node, p.Task.Repository.Alias, scope)
	})
}
