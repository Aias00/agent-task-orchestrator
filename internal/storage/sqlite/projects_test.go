package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/projectsql"
)

func TestProjectCoreFaultRollsBackIssueOutboxAndJournal(t *testing.T) {
	ctx, folder := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(folder, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(folder, "codex"))
	path := filepath.Join(folder, "tasks.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(MigrateProjects(ctx, path, "fault"))
	store, err := OpenProjects(ctx, path, "fault", false)
	must(err)
	t.Cleanup(func() { must(store.Close()) })
	app := &application.Projects{Repository: store}
	op := ports.Caller{Principal: "@local", Origin: ports.OriginCLI, Authority: ports.LocalAuthority}
	p, err := app.DefaultLocalProject(ctx, op, []ports.RepoAlias{"demo"})
	must(err)
	issue, err := app.CreateIssue(ctx, op, ports.CreateIssue{Key: "issue", Project: p.ID, Title: "Fault", Objective: "Check atomicity"})
	must(err)
	_, err = store.db.writer.ExecContext(ctx, `CREATE TRIGGER collab_fixture_fault BEFORE INSERT ON collab_requests
		WHEN NEW.request_key='queue' BEGIN SELECT RAISE(ABORT, 'synthetic fault'); END`)
	must(err)
	q := ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "queue", Expected: 1},
		Repository: "demo", Spec: ports.JSONDocument(`{"objective":"migrate"}`), Purpose: "delivery"}
	if _, err := app.QueueIssueDispatch(ctx, op, q); err == nil {
		t.Fatal("fixture failed to interrupt collaboration commit")
	}
	current, err := app.AuthorizeIssue(ctx, op, issue.ID, ports.IssueRead)
	must(err)
	if current.Revision != 1 {
		t.Fatalf("issue revision advanced without committed intent: %+v", current)
	}
	pending, err := app.ReadyProjectDispatches(ctx, 10)
	must(err)
	if len(pending) != 0 {
		t.Fatalf("fault leaked pending dispatch: %v", pending)
	}
	timeline, err := app.IssueTimeline(ctx, op, issue.ID, "", 10)
	must(err)
	if len(timeline.Items) != 1 {
		t.Fatalf("fault leaked event: %+v", timeline)
	}
	_, err = store.db.writer.ExecContext(ctx, "DROP TRIGGER collab_fixture_fault")
	must(err)
	queued, err := app.QueueIssueDispatch(ctx, op, q)
	must(err)
	pending, err = app.ReadyProjectDispatches(ctx, 10)
	must(err)
	if len(pending) != 1 || pending[0] != queued.ID {
		t.Fatalf("same key could not recover the rolled back action: %v", pending)
	}
}

func TestTriggerVCSExplicitMigrationPreservesV1IssueAndCursor(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	path := filepath.Join(dir, "tasks.db")
	control := ports.TaskControl{Authority: ports.LocalAuthority, ID: "v1-fixture"}
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fail(maintainProjects(ctx, ProjectPath(path), true, func(tx *sql.Tx, version int) error {
		if version != 0 {
			t.Fatalf("fixture started in version %d", version)
		}
		if _, err := tx.ExecContext(ctx, projectsql.Schema); err != nil {
			return err
		}
		for _, q := range []string{
			"INSERT INTO collab_meta(singleton,version,mode,authority,control_id,position) VALUES(1,1,'active','local','v1-fixture',7)",
			"INSERT INTO collab_principals(id,kind,active) VALUES('@local','human',1)",
			"INSERT INTO collab_workspaces(id,name,owner) VALUES('legacy-w','Legacy','@local')",
			`INSERT INTO collab_projects(id,workspace,name,repositories) VALUES('legacy-p','legacy-w','Legacy','["demo"]')`,
			`INSERT INTO collab_issues(id,project,position,revision,title,objective,stage,assignee,document)
			 VALUES('legacy-i','legacy-p',5,1,'Existing','Preserve it','triage','','{"id":"legacy-i","project_id":"legacy-p","title":"Existing","revision":1}')`,
			`INSERT INTO collab_events(issue,position,revision,document)
			 VALUES('legacy-i',7,1,'{"issue_id":"legacy-i","revision":1,"kind":"issue.created","actor":"@local","at":"2026-11-01T12:00:00Z"}')`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return setVersion(ctx, tx, 1)
	}))
	if store, err := OpenProjects(ctx, path, control.ID, false); err == nil {
		_ = store.Close()
		t.Fatal("v1 unexpectedly opened before explicit migration")
	}
	fail(MigrateProjects(ctx, path, control.ID))
	store, err := OpenProjects(ctx, path, control.ID, false)
	fail(err)
	defer store.Close()
	fail(store.Read(ctx, func(tx ports.ProjectReadTx) error {
		view, err := tx.Issue("legacy-i", "@local")
		if err != nil {
			return err
		}
		if view.Position != 5 || view.Issue.ID != "legacy-i" || view.Issue.Revision != 1 {
			t.Fatalf("legacy issue changed: %+v", view)
		}
		events, err := tx.Events("legacy-i", 0, 10)
		if err != nil {
			return err
		}
		if len(events) != 1 || events[0].Position != 7 || events[0].Event.Kind != "issue.created" {
			t.Fatalf("legacy cursor changed: %+v", events)
		}
		return nil
	}))
}
