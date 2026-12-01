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

func TestTeamWorkflowUpgradeRetainsProjectRequestsAndTimeline(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	db := filepath.Join(root, "tasks.db")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(MigrateProjects(ctx, db, "team"))
	store, err := OpenProjects(ctx, db, "team", false)
	must(err)
	caller := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	app := application.Projects{Repository: store}
	p, err := app.DefaultLocalProject(ctx, caller, []ports.RepoAlias{"demo"})
	must(err)
	request := ports.CreateIssue{Project: p.ID, Key: "issue-v1", Title: "Existing issue", Objective: "Preserve history"}
	issue, err := app.CreateIssue(ctx, caller, request)
	must(err)
	must(store.Close())
	// Recreate the version-1 schema from the recorded phase-two objects.
	must(maintainProjects(ctx, ProjectPath(db), false, func(tx *sql.Tx, _ int) error {
		if _, err := tx.ExecContext(ctx, `DROP TABLE collab_issue_workflow; DROP TABLE collab_team_resources; UPDATE collab_meta SET version=1`); err != nil {
			return err
		}
		return setVersion(ctx, tx, 1)
	}))
	if versionless, err := OpenProjects(ctx, db, "team", false); !record.Is(err, ports.ErrUnsupportedVersion) {
		if versionless != nil {
			_ = versionless.Close()
		}
		t.Fatalf("v1 opened before explicit upgrade: %v", err)
	}
	if err := MigrateProjects(ctx, db, "wrong-control"); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("cross-authority migration: %v", err)
	}
	must(MigrateProjects(ctx, db, "team"))
	reopened, err := OpenProjects(ctx, db, "team", false)
	must(err)
	defer reopened.Close()
	app.Repository = reopened
	retained, err := app.CreateIssue(ctx, caller, request)
	must(err)
	history, err := app.IssueTimeline(ctx, caller, issue.ID, "", 10)
	must(err)
	if retained.ID != issue.ID || len(history.Items) != 1 || history.Items[0].Kind != "issue.created" {
		t.Fatalf("v1 history changed through migration: %+v %+v", retained, history)
	}
	must(reopened.db.read(ctx, func(tx *sql.Tx) error {
		_, err := projectsql.Mode(ctx, projectsql.SQLiteTx{Tx: tx}, reopened.Control())
		return err
	}))
}
