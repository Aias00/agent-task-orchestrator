package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func ProjectPath(taskDB string) string {
	return strings.TrimSuffix(taskDB, filepath.Ext(taskDB)) + "-collaboration.db"
}

type ProjectStore struct {
	projectsql.Store
	db *database
}

func (s *ProjectStore) Close() error { return s.db.Close() }

// OpenProjects opens the explicitly migrated sidecar. Historical task files
// keep their own schema and can still be used by the Python runtime.
func OpenProjects(ctx context.Context, taskDB, controlID string, readonly bool) (*ProjectStore, error) {
	if !contract.ValidToken(controlID) {
		return nil, record.Error(ports.ErrUsage)
	}
	db, err := open(ctx, ProjectPath(taskDB), ports.ProjectSchemaVersion, ports.ErrUnsupportedVersion, readonly)
	if err != nil {
		return nil, err
	}
	s := &ProjectStore{db: db}
	s.Store = projectsql.Store{
		Binding: ports.TaskControl{Authority: ports.LocalAuthority, ID: controlID},
		Lock: func(ctx context.Context, tx projectsql.Executor, projects []ports.ProjectID) error {
			if len(projects) == 0 {
				return projectsql.LockGlobalWrites(ctx, tx)
			}
			// BEGIN IMMEDIATE already serializes writers and maintenance
			// across all connections to the sidecar.
			return nil
		},
		Tx: func(c context.Context, write bool, fn func(projectsql.Executor) error) error {
			run := db.read
			if write {
				run = db.write
			}
			return run(c, func(tx *sql.Tx) error { return fn(projectsql.SQLiteTx{Tx: tx}) })
		},
	}
	if err := s.Read(ctx, func(ports.ProjectReadTx) error { return nil }); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func MigrateProjects(ctx context.Context, taskDB, controlID string) error {
	if !contract.ValidToken(controlID) {
		return record.Error(ports.ErrUsage)
	}
	path := ProjectPath(taskDB)
	control := ports.TaskControl{Authority: ports.LocalAuthority, ID: controlID}
	return maintainProjects(ctx, path, true, func(tx *sql.Tx, version int) error {
		switch version {
		case 0:
			var objects int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&objects); err != nil {
				return err
			}
			if objects != 0 {
				return record.Error(ports.ErrUnsupportedVersion)
			}
			if _, err := tx.ExecContext(ctx, projectsql.Schema+projectsql.ExtensionSchema()); err != nil {
				return err
			}
			if err := projectsql.Seed(ctx, projectsql.SQLiteTx{Tx: tx}, control); err != nil {
				return err
			}
			return setVersion(ctx, tx, ports.ProjectSchemaVersion)
		case 1, 2, 3, 4, ports.ProjectSchemaVersion:
			var stored int
			if err := tx.QueryRowContext(ctx, "SELECT version FROM collab_meta WHERE singleton=1").Scan(&stored); err != nil {
				return err
			}
			if stored != version {
				return record.Error(ports.ErrUnsupportedVersion)
			}
			if err := projectsql.Upgrade(ctx, projectsql.SQLiteTx{Tx: tx}, control, func(ddl string) error {
				_, err := tx.ExecContext(ctx, ddl)
				return err
			}); err != nil {
				return err
			}
			return setVersion(ctx, tx, ports.ProjectSchemaVersion)
		default:
			return record.Error(ports.ErrUnsupportedVersion)
		}
	})
}

func DrainProjects(ctx context.Context, taskDB, controlID string) error {
	return setProjectMode(ctx, taskDB, controlID, ports.ProjectsDraining, false)
}

// DowngradeProjects disables writes after drain and preserves the sidecar.
// retainUnresolved acknowledges that the retained outbox still needs recovery.
func DowngradeProjects(ctx context.Context, taskDB, controlID string, retainUnresolved bool) error {
	return setProjectMode(ctx, taskDB, controlID, ports.ProjectsDisabled, retainUnresolved)
}

func setProjectMode(ctx context.Context, taskDB, controlID string, mode ports.ProjectMode, retain bool) error {
	control := ports.TaskControl{Authority: ports.LocalAuthority, ID: controlID}
	return maintainProjects(ctx, ProjectPath(taskDB), false, func(tx *sql.Tx, version int) error {
		if version != ports.ProjectSchemaVersion {
			return record.Error(ports.ErrUnsupportedVersion)
		}
		return projectsql.ChangeMode(ctx, projectsql.SQLiteTx{Tx: tx}, control, mode, retain)
	})
}

func maintainProjects(ctx context.Context, path string, create bool, action func(*sql.Tx, int) error) error {
	lease, err := lock(ctx, path+".schema.lock", true, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	return initialize(ctx, path, create, action)
}
