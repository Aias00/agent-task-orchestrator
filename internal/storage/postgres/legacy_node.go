package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
