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

func TestIssueWorkbenchExplicitCollaborationUpgrade(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(tmp, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "codex"))
	taskDB := filepath.Join(tmp, "tasks.db")
	err := maintainProjects(ctx, ProjectPath(taskDB), true, func(tx *sql.Tx, _ int) error {
		if _, err := tx.ExecContext(ctx, projectsql.Schema); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collab_meta(singleton,version,mode,authority,control_id) VALUES(1,1,'active','local','local');
			INSERT INTO collab_principals VALUES('@local','human',1);
			INSERT INTO collab_workspaces VALUES('workspace-history','Archived workspace','@local');
			INSERT INTO collab_projects VALUES('project-history','workspace-history','Historical project','[]')`); err != nil {
			return err
		}
		return setVersion(ctx, tx, 1)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenProjects(ctx, taskDB, "local", false); !record.Is(err, ports.ErrUnsupportedVersion) {
		t.Fatalf("implicitly opened v1 collaboration data: %v", err)
	}
	if err := MigrateProjects(ctx, taskDB, "invalid-control"); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("changed collaboration authority: %v", err)
	}
	if err := MigrateProjects(ctx, taskDB, "local"); err != nil {
		t.Fatal(err)
	}
	s, err := OpenProjects(ctx, taskDB, "local", false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := application.Projects{Repository: s}
	op := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	projects, err := a.Projects(ctx, op, "")
	if err != nil || len(projects) != 1 || projects[0].ID != "project-history" {
		t.Fatalf("historical project lost: %+v %v", projects, err)
	}
	v, err := a.SaveView(ctx, op, "view-after-upgrade", ports.SavedIssueView{Project: projects[0].ID, Name: "Board", Layout: "board"})
	if err != nil || v.Revision != 1 {
		t.Fatalf("new storage unavailable: %+v %v", v, err)
	}
}
