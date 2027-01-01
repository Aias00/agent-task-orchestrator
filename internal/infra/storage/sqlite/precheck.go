package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Prechecks never replace the registered worker. STOP must account for both
// process groups even if the executor exited between launch and reaping.
func (s *Local) PendingPrecheck(ctx context.Context, b ports.RunBinding) (out *ports.ProcessIdentity, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var raw string
		e := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind IN ('worker_precheck_started','worker_precheck_reaped') ORDER BY id DESC LIMIT 1`, b.Task.ID, b.RunID).Scan(&raw)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		doc, e := record.Decode[struct {
			Process *ports.ProcessIdentity `json:"process"`
		}](raw)
		if e != nil {
			return e
		}
		out = doc.Process
		if out != nil && (out.PID < 1 || out.Birth == "") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return nil
	})
	return
}
