package postgres

import (
	"errors"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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

func TestCollaborationDeliveryPostgresStandaloneRepairIndexUpgrade(t *testing.T) {
	s, ctx := testAuthority(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.MigrateProjects(ctx))
	store, err := s.OpenProjects(ctx, false)
	must(err)
	owner := ports.Caller{Principal: "repair-owner", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}
	admin := application.ProjectIdentityAdmin{Repository: store}
	must(admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: owner.Principal, Kind: ports.HumanPrincipal, Active: true}))
	app := &application.Projects{Repository: store}
	workspace, err := app.CreateWorkspace(ctx, owner, "ws", "Repair evidence")
	must(err)
	project, err := app.CreateProject(ctx, owner, "project", workspace.ID, "Project", []ports.RepoAlias{"fixture"})
	must(err)
	issue, err := app.CreateIssue(ctx, owner, ports.CreateIssue{Project: project.ID, Key: "repair", Title: "Repair", Objective: "Retain the native command"})
	must(err)
	command := ports.CommandID("command-00000000000000000000000000000001")
	must(store.Write(ctx, func(tx ports.ProjectWriteTx) error {
		return tx.PutWorkflow(issue.ID, ports.IssueWorkflow{Repair: &ports.IssueRepair{
			Standalone: true, ApplyKey: "approval", Resume: &ports.TeamRepairResume{InputRevision: 1, Command: &command},
		}})
	}))
	must(s.DrainProjects(ctx))
	must(s.DowngradeProjects(ctx, false))
	_, err = s.Pool.Exec(ctx, "UPDATE ato_collaboration.collab_issue_workflow SET repair_pending=1 WHERE issue=$1", issue.ID)
	must(err)
	_, err = s.Pool.Exec(ctx, "UPDATE ato_collaboration.collab_meta SET version=3")
	must(err)
	if _, err := s.OpenProjects(ctx, false); !record.Is(err, ports.ErrUnsupportedVersion) {
		t.Fatalf("implicit v3 upgrade: %v", err)
	}
	must(s.MigrateProjects(ctx))
	store, err = s.OpenProjects(ctx, false)
	must(err)
	must(store.Read(ctx, func(tx ports.ProjectReadTx) error {
		flow, err := tx.Workflow(issue.ID)
		if err != nil {
			return err
		}
		if flow == nil || flow.Repair.Resume == nil || *flow.Repair.Resume.Command != command || flow.Repair.AwaitingReceipt() {
			t.Fatalf("lost native repair receipt: %+v", flow)
		}
		return nil
	}))
	must(s.DrainProjects(ctx))
	must(s.DowngradeProjects(ctx, false))
}

func TestCollaborationDeliveryPostgresPreviewIntentUpgrade(t *testing.T) {
	s, ctx := testAuthority(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.MigrateProjects(ctx))
	store, err := s.OpenProjects(ctx, false)
	must(err)
	const actor = ports.PrincipalID("preview-owner")
	admin := application.ProjectIdentityAdmin{Repository: store}
	must(admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: actor, Kind: ports.HumanPrincipal, Active: true}))

	const key = ports.RequestKey("historical-preview")
	const digest = ports.SHA256("frozen-intent")
	old := ports.JSONDocument(`{"resource_id":"","task_id":"","node":"","state":"","pending":{"Placement":null,"Repository":{},"Snapshot":"fixture"}}`)
	must(store.Write(ctx, func(tx ports.ProjectWriteTx) error {
		return tx.SaveRequest(actor, key, digest, old)
	}))
	_, err = s.Pool.Exec(ctx, "DROP TABLE ato_collaboration.collab_resource_pending")
	must(err)
	_, err = s.Pool.Exec(ctx, "UPDATE ato_collaboration.collab_meta SET version=4")
	must(err)

	if _, err := s.OpenProjects(ctx, false); !record.Is(err, ports.ErrUnsupportedVersion) {
		t.Fatalf("v4 must migrate explicitly: %v", err)
	}
	must(s.MigrateProjects(ctx))
	must(s.DrainProjects(ctx))
	if err := s.DowngradeProjects(ctx, false); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("historical preview was not fenced: %v", err)
	}
	must(store.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		got, err := tx.Request(actor, key, digest)
		if err != nil {
			return err
		}
		if string(got) != string(old) {
			t.Fatalf("migration modified the request receipt: %s", got)
		}
		return tx.SettleRequest(actor, key, digest, ports.JSONDocument(`{"resource_id":"","task_id":"","node":"","state":"stopped"}`))
	}))
	must(s.DowngradeProjects(ctx, false))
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
