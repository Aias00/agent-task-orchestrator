package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
