package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

// ParentIDs enumerates the shared task identities of all parents. Visibility
// is enforced by the public task service after reading each parent binding.
func (s *Store) ParentIDs(ctx context.Context, cursor *ports.TaskID, limit int) (out []ports.TaskID, err error) {
	if limit < 1 || limit > 100 {
		return nil, record.Error(ports.ErrUsage)
	}
	if cursor != nil {
		if err := contract.RequireID(string(*cursor), "task"); err != nil {
			return nil, err
		}
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `SELECT id FROM ato_cluster.workflows WHERE id LIKE 'task-%'
			AND ($1::text IS NULL OR id COLLATE "C" > $1) ORDER BY id COLLATE "C" LIMIT $2`, cursor, limit)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, pgx.RowTo[ports.TaskID])
		return e
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
