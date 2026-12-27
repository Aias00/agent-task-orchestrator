package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

// queueLandingRepair runs inside the witnessed publication settlement. The
// task row serializes STOP, input updates and subsequent launch commands.
func (s *Store) queueLandingRepair(ctx context.Context, tx pgx.Tx, t clusterRow, prior ports.RunID) (bool, error) {
	var principal ports.PrincipalID
	var permitted bool
	err := tx.QueryRow(ctx, `SELECT c.principal, NOT m.draining AND COALESCE(
		(m.policy->'principals'->c.principal->'scopes') ? 'control', false)
		FROM ato_cluster.commands c CROSS JOIN ato_cluster.meta m
		WHERE c.task_id=$1 AND c.kind='submit' AND m.singleton`, t.Task.ID).Scan(&principal, &permitted)
	if err != nil || !permitted {
		return false, err
	}
	if err := requireParentGrant(ctx, tx, principal, t.Placement.Node.Node, t.Placement.Repo); err != nil {
		if record.Is(err, ports.ErrForbidden) {
			return false, nil
		}
		return false, err
	}
	id, err := record.ID("command")
	if err != nil {
		return false, err
	}
	version := t.Version + 1
	const automatic = `{"automatic":true}`
	digest, err := s.canonical(map[string]any{"task_id": t.Task.ID, "kind": ports.CommandResume, "version": version,
		"payload": record.Document(automatic)})
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO ato_cluster.commands(command_id,task_id,kind,principal,version,payload,digest)
		VALUES($1,$2,'resume',$3,$4,$5::jsonb,$6)`, id, t.Task.ID, principal, version, automatic, record.Digest(digest)); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE ato_cluster.tasks SET control_version=$1,reserved=true,status='queued',error=NULL,
		updated_at=clock_timestamp() WHERE task_id=$2`, version, t.Task.ID); err != nil {
		return false, err
	}
	err = s.traceDAG(ctx, tx, t.Task.ID, []ports.LifecycleEntry{{TaskID: t.Task.ID, RunID: &prior, CommandID: ports.CommandID(id),
		Kind: "controller_command", State: "pending", Facts: map[string]any{"operation": "resume", "reason": ports.ErrLandingRepairRequired}}})
	return err == nil, err
}
