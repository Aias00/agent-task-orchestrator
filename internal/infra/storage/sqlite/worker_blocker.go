package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) WorkerBlocker(ctx context.Context, task ports.TaskID, run ports.RunID) (out *ports.WorkerBlockerReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var event ports.EventID
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events
			WHERE task_id=? AND run_id=? AND kind='worker_finished' ORDER BY id DESC LIMIT 1`, task, run).Scan(&event, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			out = record.WorkerBlocker(raw, run, event)
		}
		return err
	})
	return
}
