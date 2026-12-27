package postgres

import (
	"errors"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestProjectCorePostgresMigrationAndHistory(t *testing.T) {
	s, ctx := testAuthority(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.OpenProjects(ctx, false); !record.Is(err, ports.ErrClusterSchemaMismatch) {
		t.Fatalf("unexpected unmigrated schema result: %v", err)
	}
	must(s.MigrateProjects(ctx))
	store, err := s.OpenProjects(ctx, false)
	must(err)
	admin := application.ProjectIdentityAdmin{Repository: store}
	for _, id := range []ports.PrincipalID{"fixture-owner", "fixture-guest"} {
		must(admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: id, Kind: ports.HumanPrincipal, Active: true}))
	}
	call := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "fixture-owner"}
	guest := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "fixture-guest"}
	app := &application.Projects{Repository: store}
	w, err := app.CreateWorkspace(ctx, call, "pg-w", "Team")
	must(err)
	p, err := app.CreateProject(ctx, call, "pg-p", w.ID, "Demo", []ports.RepoAlias{"fixture"})
	must(err)
	_, err = app.SetProjectMember(ctx, call, "pg-m", ports.ProjectMembership{Project: p.ID, Principal: guest.Principal, Role: ports.ProjectGuest, Active: true})
	must(err)
	i, err := app.CreateIssue(ctx, call, ports.CreateIssue{Project: p.ID, Key: "pg-i", Title: "Interface migration", Objective: "Create a durable link"})
	must(err)
	updated, err := app.ShareIssue(ctx, call, ports.IssueMutation{Issue: i.ID, Key: "pg-share", Expected: 1}, guest.Principal, true)
	must(err)
	page, err := app.FindIssues(ctx, guest, ports.FindIssues{Project: p.ID, Search: "migration", Limit: 1})
	must(err)
	if len(page.Items) != 1 || page.Items[0].Revision != updated.Revision {
		t.Fatalf("wrong PG guest visibility: %+v", page)
	}
	_, err = app.UpdateIssue(ctx, call, ports.IssueMutation{Issue: i.ID, Key: "pg-stale", Expected: 1}, ports.IssuePatch{})
	var stale *ports.IssueConflict
	if !errors.As(err, &stale) || stale.Current.Revision != 2 || len(stale.Fields) != 1 || stale.Fields[0] != "sharing" {
		t.Fatalf("PG CAS lost history: %v", err)
	}
	node := ports.NodeID("node")
	queued, err := app.QueueIssueDispatch(ctx, call, ports.QueueIssueDispatch{
		IssueMutation: ports.IssueMutation{Issue: i.ID, Key: "pg-dispatch", Expected: 2},
		Repository:    "fixture", Node: &node, Spec: ports.JSONDocument(`{"objective":"migrate"}`), Purpose: "delivery",
	})
	must(err)
	must(s.DrainProjects(ctx))
	if err := s.DowngradeProjects(ctx, false); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("unresolved PG outbox was not fenced: %v", err)
	}
	must(s.DowngradeProjects(ctx, true))
	retained, err := app.IssueDispatch(ctx, call, i.ID, queued.ID)
	must(err)
	if retained != queued {
		t.Fatalf("PG rollback discarded action: %+v", retained)
	}
	health, err := s.Health(ctx, call)
	must(err)
	if health.Schema == nil || *health.Schema != ports.PGSchemaVersion {
		t.Fatalf("collaboration changed legacy authority schema: %+v", health)
	}
	must(s.MigrateProjects(ctx))
	next, err := app.FindIssues(ctx, guest, ports.FindIssues{Project: p.ID, Search: "migration", Cursor: page.NextCursor})
	must(err)
	if len(next.Items) != 0 {
		t.Fatalf("PG cursor reset after rollback: %+v", next)
	}
}

func TestParentObserverAllowsProjectWrites(t *testing.T) {
	s, ctx := testAuthority(t)
	if err := s.MigrateProjects(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := s.OpenProjects(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	release, err := s.AcquireParentObserver(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	caller := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "fixture-owner"}
	admin := application.ProjectIdentityAdmin{Repository: store}
	if err := admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: caller.Principal, Kind: ports.HumanPrincipal, Active: true}); err != nil {
		t.Fatalf("global write while observer held: %v", err)
	}
	app := application.Projects{Repository: store}
	workspace, err := app.CreateWorkspace(ctx, caller, "workspace", "Team")
	if err != nil {
		t.Fatal(err)
	}
	project, err := app.CreateProject(ctx, caller, "project", workspace.ID, "Project", []ports.RepoAlias{"fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.CreateIssue(ctx, caller, ports.CreateIssue{Project: project.ID, Key: "issue", Title: "Review", Objective: "Review changes"}); err != nil {
		t.Fatalf("project write while observer held: %v", err)
	}
}
