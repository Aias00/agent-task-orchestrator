package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

//go:embed local.sql
var localDDL string

//go:embed review_responses.sql
var reviewResponsesDDL string

//go:embed maintenance.sql
var maintenanceDDL string

const notificationRollbackSchema = 6

//go:embed host_check_handoff.sql
var hostCheckHandoffDDL string

const quarantine = `delivery_json=json_object('previous_state',state,'previous_error',error,'previous_updated_at',updated_at),
	state='unknown',error='LEGACY_DELIVERY_UNCONFIRMED',receipt_id=NULL`

const legacyNoticeTrigger = `CREATE TRIGGER IF NOT EXISTS notifications_legacy_insert
	AFTER INSERT ON notifications WHEN NEW.delivery_json IS NULL AND NEW.state IN ('pending','claimed')
	BEGIN UPDATE notifications SET ` + quarantine + ` WHERE id=NEW.id; END`

type Local struct {
	*database
	codec        ports.ContractCodec
	instance     ports.InstanceID
	inspector    ports.ProcessInspector
	timelineFile os.FileInfo
	stopWaitMu   sync.Mutex
	stopWait     map[ports.TaskID]stopRecoveryKey
}

func OpenLocal(ctx context.Context, path string, codec ports.ContractCodec, instance ports.InstanceID, readonly bool, inspector ...ports.ProcessInspector) (*Local, error) {
	info, _ := os.Stat(path)
	db, err := open(ctx, path, ports.LocalSchemaVersion, ports.ErrLocalSchemaMismatch, readonly)
	if err != nil {
		return nil, err
	}
	s := &Local{database: db, codec: codec, instance: instance, timelineFile: info}
	if len(inspector) > 0 {
		s.inspector = inspector[0]
	}
	return s, nil
}

func InitializeLocal(ctx context.Context, path string) error {
	return localMaintenance(ctx, path, true, ports.NotificationUpgrade)
}

// MigrateLocal is an explicit maintenance command. The caller is responsible
// for draining historical owners and retaining a consistent backup.
func MigrateLocal(ctx context.Context, path string, mode ports.NotificationSchemaMode) (int, error) {
	switch mode {
	case ports.NotificationUpgrade:
		return ports.LocalSchemaVersion, localMaintenance(ctx, path, false, mode)
	case ports.NotificationRollback:
		return notificationRollbackSchema, localMaintenance(ctx, path, false, mode)
	default:
		return 0, record.Error(ports.ErrUsage)
	}
}

func (s *Local) NotificationSchema(ctx context.Context, mode ports.NotificationSchemaMode) (int, error) {
	if s.writer == nil {
		return 0, record.Error(ports.ErrForbidden)
	}
	return MigrateLocal(ctx, s.path, mode)
}

func localMaintenance(ctx context.Context, path string, create bool, mode ports.NotificationSchemaMode) error {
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
	return initialize(ctx, path, create, func(tx *sql.Tx, v int) error {
		if v < 0 || v > ports.LocalSchemaVersion || (create && v != 0 && v != ports.LocalSchemaVersion) || (!create && v == 0) {
			return record.Error(ports.ErrLocalSchemaMismatch)
		}
		if (mode == ports.NotificationUpgrade && v == ports.LocalSchemaVersion) || (mode == ports.NotificationRollback && v == notificationRollbackSchema) {
			return nil
		}
		if v != 0 {
			draining, err := drainState(ctx, tx)
			if err != nil {
				return err
			}
			if !draining {
				return record.Error(ports.ErrBusy)
			}
		}
		if mode == ports.NotificationRollback {
			if v != 7 && v != ports.LocalSchemaVersion {
				return record.Error(ports.ErrLocalSchemaMismatch)
			}
			var pending bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE reason=?)
				OR EXISTS(SELECT 1 FROM runs WHERE phase='settled' AND child_pid IS NOT NULL)`, ports.ErrHostCheckHandoffPending).Scan(&pending); err != nil {
				return err
			}
			if pending {
				return record.Error(ports.ErrHostCheckHandoffPending)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE notifications SET `+quarantine+`,updated_at=? WHERE state IN ('pending','claimed')`, record.Now()); err != nil {
				return err
			}
			var hasOutbox bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='notification_outbox' AND type='table')").Scan(&hasOutbox); err != nil {
				return err
			}
			if hasOutbox {
				if _, err := tx.ExecContext(ctx, "UPDATE notification_outbox SET state='cancelled' WHERE state='pending'"); err != nil {
					return err
				}
			}
			return setVersion(ctx, tx, notificationRollbackSchema)
		}
		if _, err := tx.ExecContext(ctx, localDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, record.BoardNotificationDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, maintenanceDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, reviewResponsesDDL); err != nil {
			return err
		}
		for _, column := range []struct{ table, name, typ string }{
			{"tasks", "spec_timeout_source", "TEXT"}, {"tasks", "reviewer_sources_json", "TEXT"},
			{"runs", "timeout_seconds", "INTEGER"}, {"runs", "timeout_source", "TEXT"}, {"runs", "child_pid", "INTEGER"},
			{"runs", "child_pid_identity", "TEXT"}, {"runs", "worker_timed_out", "INTEGER"},
			{"checks", "attempt", "INTEGER"}, {"checks", "diagnostic_json", "TEXT"}, {"checks", "product_id", "TEXT"}, {"checks", "base_commit", "TEXT"},
			{"reviews", "product_id", "TEXT"}, {"reviews", "reviewer_sha256", "TEXT"},
			{"review_groups", "cross_review", "INTEGER NOT NULL DEFAULT 0 CHECK(cross_review IN (0,1))"},
			{"notifications", "delivery_json", "TEXT"},
		} {
			var exists bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", column.table, column.name).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				if _, err := tx.ExecContext(ctx, "ALTER TABLE "+column.table+" ADD COLUMN "+column.name+" "+column.typ); err != nil {
					return err
				}
			}
		}
		var acpxCurrent bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('acpx_reviews') WHERE name='member_id')").Scan(&acpxCurrent); err != nil {
			return err
		}
		if !acpxCurrent {
			start := strings.Index(localDDL, "CREATE TABLE IF NOT EXISTS acpx_reviews (")
			end := start + strings.Index(localDDL[start:], ";")
			if _, err := tx.ExecContext(ctx, `ALTER TABLE acpx_reviews RENAME TO acpx_reviews_legacy;`+localDDL[start:end]+
				`; INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json,launch_json,dispatch_json,receipt_json,cleanup,bridge_closed)
				SELECT request_id,task_id,run_id,round,bridge_json,launch_json,dispatch_json,receipt_json,cleanup,bridge_closed FROM acpx_reviews_legacy ORDER BY rowid;
				DROP TABLE acpx_reviews_legacy; CREATE INDEX idx_acpx_reviews_task ON acpx_reviews(task_id);`); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE notifications SET `+quarantine+`,updated_at=? WHERE delivery_json IS NULL AND state IN ('pending','claimed')`, record.Now()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, legacyNoticeTrigger); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_checks_attempt ON checks(task_id,run_id,attempt,criterion_id) WHERE attempt IS NOT NULL`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, hostCheckHandoffDDL); err != nil {
			return err
		}
		return setVersion(ctx, tx, ports.LocalSchemaVersion)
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

// DrainLegacyLocal records admission drain in an existing schema-5 or schema-6 database.
// The operator must stop legacy writers that do not honor runtime_maintenance.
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
		if v != 5 && v != notificationRollbackSchema && v != 7 {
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
