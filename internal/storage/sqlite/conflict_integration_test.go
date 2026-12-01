package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestConflictIntegrationUpgradeWorkbenchV2(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	taskDB := filepath.Join(root, "tasks.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// The shipped Workbench variant used version 2 with only its extension.
	must(maintainProjects(ctx, ProjectPath(taskDB), true, func(tx *sql.Tx, _ int) error {
		_, err := tx.ExecContext(ctx, projectsql.Schema+projectsql.WorkbenchSchema+`
			INSERT INTO collab_meta(singleton,version,mode,authority,control_id,position)
				VALUES(1,2,'active','local','fixture',17);
			INSERT INTO collab_principals(id,kind,active) VALUES('@local','human',1);
			INSERT INTO collab_workbench(kind,scope,id,revision,document)
				VALUES('draft','@local','draft-00000000000000000000000000000001',1,'{"title":"legacy draft","revision":1}');
		`)
		if err != nil {
			return err
		}
		return setVersion(ctx, tx, 2)
	}))
	if store, err := OpenProjects(ctx, taskDB, "fixture", false); !record.Is(err, ports.ErrUnsupportedVersion) {
		if store != nil {
			must(store.Close())
		}
		t.Fatalf("old sidecar opened without an explicit upgrade: %v", err)
	}
	if err := MigrateProjects(ctx, taskDB, "other"); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("migration accepted another authority: %v", err)
	}
	must(MigrateProjects(ctx, taskDB, "fixture"))
	must(MigrateProjects(ctx, taskDB, "fixture"))
	store, err := OpenProjects(ctx, taskDB, "fixture", false)
	must(err)
	defer store.Close()
	app := application.Projects{Repository: store}
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
	project, err := app.DefaultLocalProject(ctx, caller, []ports.RepoAlias{"demo"})
	must(err)
	must(store.Read(ctx, func(tx ports.ProjectReadTx) error {
		draft, err := tx.WorkbenchRecord("draft", "@local", "draft-00000000000000000000000000000001", 1)
		if err != nil {
			return err
		}
		if string(draft.Document) != `{"title":"legacy draft","revision":1}` {
			t.Fatalf("upgrade changed the retained record: %s", draft.Document)
		}
		if _, err := tx.Resources(project.ID, "", 1); err != nil {
			return err
		}
		if _, err := tx.TeamResources(project.ID, ports.TeamSkill); err != nil {
			return err
		}
		if _, err := tx.ReadyTriggers(1); err != nil {
			return err
		}
		_, err = tx.VCSReceipts("", 1)
		return err
	}))
	var position int
	must(store.db.reader.QueryRowContext(ctx, "SELECT position FROM collab_meta WHERE singleton=1").Scan(&position))
	if position != 17 {
		t.Fatalf("upgrade restarted the shared position counter: %d", position)
	}
}
