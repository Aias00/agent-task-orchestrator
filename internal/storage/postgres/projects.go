package postgres

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

type projectTx struct{ pgx.Tx }

func (t projectTx) Exec(ctx context.Context, q string, args ...any) (int64, error) {
	result, err := t.Tx.Exec(ctx, q, args...)
	return result.RowsAffected(), err
}

func (t projectTx) Query(ctx context.Context, q string, args ...any) (projectsql.Rows, error) {
	return t.Tx.Query(ctx, q, args...)
}

func (t projectTx) QueryRow(ctx context.Context, q string, args ...any) projectsql.Row {
	return t.Tx.QueryRow(ctx, q, args...)
}

func (t projectTx) Now(ctx context.Context) (time.Time, error) {
	var current time.Time
	err := t.Tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&current)
	return current, err
}

func (s *Store) projectControl() ports.TaskControl {
	return ports.TaskControl{Authority: ports.ClusterAuthority, ID: string(s.Cluster)}
}

func projectSearchPath(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SET LOCAL search_path TO ato_collaboration, pg_catalog")
	return err
}

// OpenProjects checks the independent collaboration schema without altering
// the task authority's schema version or performing any implicit migration.
func (s *Store) OpenProjects(ctx context.Context, readonly bool) (ports.ProjectRepository, error) {
	var present bool
	if err := s.tx(ctx, true, true, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT to_regclass('ato_collaboration.collab_meta') IS NOT NULL").Scan(&present)
	}); err != nil {
		return nil, err
	}
	if !present {
		return nil, record.Error(ports.ErrClusterSchemaMismatch)
	}
	repo := projectsql.Store{
		Binding: s.projectControl(),
		Tx: func(ctx context.Context, write bool, fn func(projectsql.Executor) error) error {
			if write && readonly {
				return record.Error(ports.ErrForbidden)
			}
			return s.tx(ctx, !write, true, func(tx pgx.Tx) error {
				var exists bool
				if err := tx.QueryRow(ctx, "SELECT to_regclass('ato_collaboration.collab_meta') IS NOT NULL").Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return record.Error(ports.ErrClusterSchemaMismatch)
				}
				if err := projectSearchPath(ctx, tx); err != nil {
					return err
				}
				return fn(projectTx{Tx: tx})
			})
		},
	}
	if err := repo.Read(ctx, func(ports.ProjectReadTx) error { return nil }); err != nil {
		return nil, err
	}
	return repo, nil
}

func (s *Store) MigrateProjects(ctx context.Context) error {
	return s.maintainProjects(ctx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regnamespace('ato_collaboration') IS NOT NULL").Scan(&exists); err != nil {
			return err
		}
		if !exists {
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
<<<<<<< bbd0ebabc83b09800f53b15acfecbe08060ae62f
			if err := execDDL(ctx, tx, "CREATE SCHEMA ato_collaboration", projectsql.Schema, projectsql.WorkbenchSchema); err != nil {
=======
			if err := execDDL(ctx, tx, "CREATE SCHEMA ato_collaboration", projectsql.Schema, projectsql.ResourcesSchema); err != nil {
>>>>>>> e7e2582090a048d7866f24414cd3dda3fa384a53
=======
			if err := execDDL(ctx, tx, "CREATE SCHEMA ato_collaboration", projectsql.Schema, projectsql.TeamSchema); err != nil {
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
=======
			if err := execDDL(ctx, tx, "CREATE SCHEMA ato_collaboration", projectsql.Schema+projectsql.AutomationSchema); err != nil {
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
				return err
			}
			return projectsql.Seed(ctx, projectTx{Tx: tx}, s.projectControl())
		}
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
<<<<<<< bbd0ebabc83b09800f53b15acfecbe08060ae62f
		if err := projectsql.UpgradeWorkbench(ctx, projectTx{Tx: tx}, s.projectControl()); err != nil {
=======
		if err := projectsql.UpgradeResources(ctx, projectTx{Tx: tx}, s.projectControl()); err != nil {
>>>>>>> e7e2582090a048d7866f24414cd3dda3fa384a53
			return err
		}
=======
		var version int
		if err := tx.QueryRow(ctx, "SELECT version FROM collab_meta WHERE singleton=1").Scan(&version); err != nil {
			return err
		}
		if version == 1 {
			return projectsql.UpgradeAutomation(ctx, projectTx{Tx: tx}, s.projectControl(), func() error {
				return execDDL(ctx, tx, projectsql.AutomationSchema)
			})
		}
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
		return projectsql.ChangeMode(ctx, projectTx{Tx: tx}, s.projectControl(), ports.ProjectsActive, false)
=======
		return projectsql.Upgrade(ctx, projectTx{Tx: tx}, s.projectControl(), func() error { return execDDL(ctx, tx, projectsql.TeamSchema) })
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
	})
}

func (s *Store) DrainProjects(ctx context.Context) error {
	return s.setProjectMode(ctx, ports.ProjectsDraining, false)
}

func (s *Store) DowngradeProjects(ctx context.Context, retainUnresolved bool) error {
	return s.setProjectMode(ctx, ports.ProjectsDisabled, retainUnresolved)
}

func (s *Store) setProjectMode(ctx context.Context, mode ports.ProjectMode, retain bool) error {
	return s.maintainProjects(ctx, func(tx pgx.Tx) error {
		return projectsql.ChangeMode(ctx, projectTx{Tx: tx}, s.projectControl(), mode, retain)
	})
}

func (s *Store) maintainProjects(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(817263021)"); err != nil {
			return err
		}
		if err := projectSearchPath(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}
