package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
<<<<<<< bbd0ebabc83b09800f53b15acfecbe08060ae62f
			if _, err := tx.ExecContext(ctx, projectsql.Schema+projectsql.WorkbenchSchema); err != nil {
=======
			if _, err := tx.ExecContext(ctx, projectsql.Schema+projectsql.ResourcesSchema); err != nil {
>>>>>>> e7e2582090a048d7866f24414cd3dda3fa384a53
=======
			if _, err := tx.ExecContext(ctx, projectsql.Schema+projectsql.TeamSchema); err != nil {
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
=======
			if _, err := tx.ExecContext(ctx, projectsql.Schema+projectsql.AutomationSchema); err != nil {
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
				return err
			}
			if err := projectsql.Seed(ctx, projectsql.SQLiteTx{Tx: tx}, control); err != nil {
				return err
			}
			return setVersion(ctx, tx, ports.ProjectSchemaVersion)
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
<<<<<<< bbd0ebabc83b09800f53b15acfecbe08060ae62f
		case 1:
			if err := projectsql.UpgradeWorkbench(ctx, projectsql.SQLiteTx{Tx: tx}, control); err != nil {
=======
		case 1, ports.ProjectSchemaVersion:
			if err := projectsql.UpgradeResources(ctx, projectsql.SQLiteTx{Tx: tx}, control); err != nil {
>>>>>>> e7e2582090a048d7866f24414cd3dda3fa384a53
				return err
			}
			if err := setVersion(ctx, tx, ports.ProjectSchemaVersion); err != nil {
				return err
			}
<<<<<<< bbd0ebabc83b09800f53b15acfecbe08060ae62f
			fallthrough
=======
		case 1:
			err := projectsql.UpgradeAutomation(ctx, projectsql.SQLiteTx{Tx: tx}, control, func() error {
				_, err := tx.ExecContext(ctx, projectsql.AutomationSchema)
				return err
			})
			if err != nil {
				return err
			}
			return setVersion(ctx, tx, ports.ProjectSchemaVersion)
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
		case ports.ProjectSchemaVersion:
=======
>>>>>>> e7e2582090a048d7866f24414cd3dda3fa384a53
			return projectsql.ChangeMode(ctx, projectsql.SQLiteTx{Tx: tx}, control, ports.ProjectsActive, false)
=======
		case 1, ports.ProjectSchemaVersion:
			if err := projectsql.Upgrade(ctx, projectsql.SQLiteTx{Tx: tx}, control, func() error {
				_, err := tx.ExecContext(ctx, projectsql.TeamSchema)
				return err
			}); err != nil {
				return err
			}
			return setVersion(ctx, tx, ports.ProjectSchemaVersion)
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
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
