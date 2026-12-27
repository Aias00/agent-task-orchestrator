package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// LockWorkerMaintenance holds the lock used by local and cluster run
// preparation, including child and follow-up runs, across the installation.
func (s *Local) LockWorkerMaintenance(ctx context.Context) (ports.FileLease, error) {
	lease, err := lock(ctx, s.path+".maintenance.lock", true, false)
	if err != nil {
		return nil, err
	}
	var busy bool
	err = s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM runs WHERE phase IN ('launching','running') OR settled_at IS NULL)").Scan(&busy)
	})
	if err != nil || busy {
		_ = lease.Release()
		return nil, record.Error(ports.ErrBusy)
	}
	return lease, nil
}
