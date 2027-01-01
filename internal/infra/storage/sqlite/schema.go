package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

//go:embed local.sql
var localDDL string

//go:embed review_responses.sql
var reviewResponsesDDL string

//go:embed maintenance.sql
var maintenanceDDL string

//go:embed host_check_handoff.sql
var hostCheckHandoffDDL string

// Frozen generation evidence stays in the execution authority. Public task
// events carry neither historic contracts nor reviewer documents.
const generationArchiveDDL = `CREATE TABLE IF NOT EXISTS budget_execution_head(
 local_task TEXT PRIMARY KEY REFERENCES tasks(id),
 ledger_version INTEGER NOT NULL,
 admission TEXT NOT NULL,
 admission_sha TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS execution_archive(
 task_id TEXT NOT NULL REFERENCES tasks(id),
 generation INTEGER NOT NULL CHECK (generation>=0),
 previous_run TEXT,
 evidence TEXT NOT NULL,
 digest TEXT NOT NULL,
 PRIMARY KEY(task_id,generation)
);`

const standaloneUpgradeSchema = 7

type Local struct {
	*database
	codec      ports.ContractCodec
	instance   ports.InstanceID
	inspector  ports.ProcessInspector
	ledgerFile os.FileInfo
	stopWaitMu sync.Mutex
	stopWait   map[ports.TaskID]stopRecoveryKey
}

func OpenLocal(ctx context.Context, path string, codec ports.ContractCodec, instance ports.InstanceID, readonly bool, inspector ...ports.ProcessInspector) (*Local, error) {
	info, _ := os.Stat(path)
	db, err := open(ctx, path, ports.LocalSchemaVersion, ports.ErrLocalSchemaMismatch, readonly)
	if err != nil {
		return nil, err
	}
	s := &Local{database: db, codec: codec, instance: instance, ledgerFile: info}
	if len(inspector) > 0 {
		s.inspector = inspector[0]
	}
	return s, nil
}

func (s *Local) ledgerStat() (*syscall.Stat_t, bool) {
	info, err := os.Stat(s.path)
	if err != nil || s.ledgerFile == nil || !os.SameFile(s.ledgerFile, info) {
		return nil, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return stat, ok
}

// LedgerIdentity binds merged views to the file opened by this reader, even
// when a stable layout path is redirected or its database is replaced.
func (s *Local) LedgerIdentity() (ports.SHA256, error) {
	stat, ok := s.ledgerStat()
	if !ok {
		return "", contract.Error(ports.ErrStaleRequest, nil)
	}
	return contract.Digest([]any{"ato.local-ledger.v1", stat.Dev, stat.Ino, s.instance})
}

func InitializeLocal(ctx context.Context, path string) error {
	return InitializeExecutionLedger(ctx, path, "")
}

// InitializeExecutionLedger records a node-only role in the same transaction
// as schema creation. A detached copy must never become a standalone writer.
func InitializeExecutionLedger(ctx context.Context, path string, instance ports.InstanceID) error {
	return localMaintenance(ctx, path, true, func(tx *sql.Tx, v int) error {
		switch v {
		case ports.LocalSchemaVersion:
			if instance != "" {
				var saved ports.InstanceID
				if err := tx.QueryRowContext(ctx, "SELECT instance FROM embedded_execution").Scan(&saved); err != nil || saved != instance {
					return record.Error(ports.ErrBindingChanged)
				}
			}
			return nil
		case 0:
		default:
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		for _, ddl := range []string{localDDL, record.BoardNotificationDDL, maintenanceDDL,
			reviewResponsesDDL, hostCheckHandoffDDL, generationArchiveDDL, budget.SuccessorBudgetDDL} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		if instance != "" {
			if _, err := tx.ExecContext(ctx, "CREATE TABLE embedded_execution(instance TEXT PRIMARY KEY NOT NULL)"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO embedded_execution VALUES(?)", instance); err != nil {
				return err
			}
		}
		return setVersion(ctx, tx, ports.LocalSchemaVersion)
	})
}

func localMaintenance(ctx context.Context, path string, create bool, action func(*sql.Tx, int) error) error {
	maintenance, err := lock(ctx, path+".maintenance.lock", true, false)
	if err != nil {
		return err
	}
	defer maintenance.Release()
	observer, err := lock(ctx, filepath.Join(filepath.Dir(path), "observer.lock"), true, false)
	if err != nil {
		return err
	}
	defer observer.Release()
	return initialize(ctx, path, create, action)
}

// MigrateLocal upgrades a drained standalone schema 7 or 8 ledger. The operator
// stops the old writer and retains a consistent backup before migrating.
func MigrateLocal(ctx context.Context, path string) (int, error) {
	err := localMaintenance(ctx, path, false, func(tx *sql.Tx, v int) error {
		switch v {
		case ports.LocalSchemaVersion:
			return nil
		case standaloneUpgradeSchema, 8:
		default:
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		draining, err := drainState(ctx, tx)
		if err != nil {
			return err
		}
		if !draining {
			return record.Error(ports.ErrBusy)
		}
		if _, err := tx.ExecContext(ctx, budget.SuccessorBudgetDDL+generationArchiveDDL+hostCheckHandoffDDL+`CREATE INDEX IF NOT EXISTS idx_events_task_kind ON events(task_id, kind, id);`); err != nil {
			return err
		}
		return setVersion(ctx, tx, ports.LocalSchemaVersion)
	})
	if err != nil {
		return 0, err
	}
	return ports.LocalSchemaVersion, nil
}

// DrainLegacyLocal persists admission drain on the schema 7 or 8 source or rehearsal copy.
func DrainLegacyLocal(ctx context.Context, path string, actor ports.PrincipalID) error {
	if actor == "" {
		return record.Error(ports.ErrUsage)
	}
	maintenance, err := lock(ctx, path+".maintenance.lock", true, false)
	if err != nil {
		return err
	}
	defer maintenance.Release()
	return initialize(ctx, path, false, func(tx *sql.Tx, v int) error {
		if v != standaloneUpgradeSchema && v != 8 {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		if _, err := tx.ExecContext(ctx, maintenanceDDL); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO runtime_maintenance(id,draining,changed_at,actor) VALUES(1,1,?,?)
			ON CONFLICT(id) DO UPDATE SET draining=1,changed_at=excluded.changed_at,actor=excluded.actor
			WHERE runtime_maintenance.draining=0`, record.Now(), actor)
		return err
	})
}

func drainState(ctx context.Context, tx queryer) (bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='runtime_maintenance' AND type='table')").Scan(&exists); err != nil || !exists {
		return false, err
	}
	var draining bool
	err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT draining FROM runtime_maintenance WHERE id=1),0)").Scan(&draining)
	return draining, err
}

// ExecutionInstance distinguishes legacy databases without migrating them.
func (s *Local) ExecutionInstance(ctx context.Context) (instance ports.InstanceID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='embedded_execution')").Scan(&exists); err != nil || !exists {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT instance FROM embedded_execution").Scan(&instance); err != nil || instance == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	})
	return
}
