package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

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
	legacy, err := a.Views(ctx, op, v.Project, "", 10)
	if err != nil || len(legacy.Items) != 1 || legacy.Items[0].Execution != nil {
		t.Fatalf("legacy view decode: %+v %v", legacy, err)
	}
	v.Execution = &ports.SavedExecutionView{
		View: "board", Search: "run:fixture", GroupBy: "none", Sort: "recent", Properties: []string{}, HidePassed: false,
	}
	v, err = a.SaveView(ctx, op, "view-with-execution", v)
	if err != nil || v.Revision != 2 {
		t.Fatalf("save execution view: %+v %v", v, err)
	}
	views, err := a.Views(ctx, op, v.Project, "", 10)
	if err != nil || len(views.Items) != 1 || views.Items[0].Execution == nil ||
		views.Items[0].Execution.Search != "run:fixture" || views.Items[0].Execution.Properties == nil || views.Items[0].Execution.HidePassed {
		t.Fatalf("read execution view: %+v %v", views, err)
	}
}

func TestProjectResourcesMigratesExistingCollaboration(t *testing.T) {
	ctx, folder := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(folder, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(folder, "codex"))
	path := filepath.Join(folder, "tasks.db")
	control := ports.TaskControl{Authority: ports.LocalAuthority, ID: "fixture"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(maintainProjects(ctx, ProjectPath(path), true, func(tx *sql.Tx, _ int) error {
		if _, err := tx.ExecContext(ctx, projectsql.Schema); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO collab_meta(singleton,version,mode,authority,control_id) VALUES(1,1,'active','local','fixture');
			INSERT INTO collab_principals(id,kind,active) VALUES('@local','human',1);
			INSERT INTO collab_workspaces(id,name,owner) VALUES('workspace-00000000000000000000000000000001','Fixture','@local');
			INSERT INTO collab_projects(id,workspace,name,repositories) VALUES
			('project-00000000000000000000000000000001','workspace-00000000000000000000000000000001','Existing','["demo"]')`); err != nil {
			return err
		}
		return setVersion(ctx, tx, 1)
	}))
	must(MigrateProjects(ctx, path, control.ID))
	must(MigrateProjects(ctx, path, control.ID))
	store, err := OpenProjects(ctx, path, control.ID, false)
	must(err)
	defer store.Close()
	project := ports.ProjectID("project-00000000000000000000000000000001")
	must(store.Read(ctx, func(tx ports.ProjectReadTx) error {
		retained, err := tx.Project(project)
		if err != nil {
			return err
		}
		if retained.Name != "Existing" || len(retained.Repositories) != 1 || retained.Repositories[0] != "demo" {
			t.Fatalf("existing project changed during upgrade: %+v", retained)
		}
		items, err := tx.Resources(project, "", 2)
		if len(items) != 0 {
			t.Fatalf("upgrade fabricated resource evidence: %+v", items)
		}
		return err
	}))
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

func TestProjectsDisabledResetsExpiredInFlightTriggersAndVCS(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	path := filepath.Join(dir, "tasks.db")
	const control = "drain-reset"
	fail := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fail(MigrateProjects(ctx, path, control))
	store, err := OpenProjects(ctx, path, control, false)
	fail(err)
	defer store.Close()

	app := &application.Projects{Repository: store}
	op := ports.Caller{Principal: "@local", Origin: ports.OriginCLI, Authority: ports.LocalAuthority}
	p, err := app.DefaultLocalProject(ctx, op, []ports.RepoAlias{"demo"})
	fail(err)
	issue, err := app.CreateIssue(ctx, op, ports.CreateIssue{Key: "iss", Project: p.ID, Title: "Drain", Objective: "Verify expired in_flight drain"})
	fail(err)

	expired := time.Now().UTC().Add(-2 * time.Minute)
	fail(store.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.InsertTriggerVersion(ports.TriggerVersion{
			Rule: ports.TriggerRule{Project: p.ID, ID: "r1", Version: 1},
		}); err != nil {
			return err
		}
		if err := tx.InsertTriggerRecord(ports.TriggerRecord{
			Receipt:    ports.TriggerReceipt{ID: "trig-unissued", Project: p.ID, Rule: "r1", Version: 1, State: "in_flight", At: expired},
			LeaseUntil: expired,
			Issued:     false,
		}); err != nil {
			return err
		}
		if err := tx.InsertTriggerRecord(ports.TriggerRecord{
			Receipt:    ports.TriggerReceipt{ID: "trig-issued", Project: p.ID, Rule: "r1", Version: 1, State: "in_flight", At: expired},
			LeaseUntil: expired,
			Issued:     true,
		}); err != nil {
			return err
		}
		if err := tx.InsertVCSIntent(ports.VCSIntent{
			Receipt:    ports.VCSReceipt{ID: "vcs-unissued", Subject: ports.VCSSubject{Project: p.ID, Issue: issue.ID}, State: "in_flight"},
			LeaseUntil: expired,
			Issued:     false,
		}); err != nil {
			return err
		}
		return tx.InsertVCSIntent(ports.VCSIntent{
			Receipt:    ports.VCSReceipt{ID: "vcs-issued", Subject: ports.VCSSubject{Project: p.ID, Issue: issue.ID}, State: "in_flight"},
			LeaseUntil: expired,
			Issued:     true,
		})
	}))

	fail(DrainProjects(ctx, path, control))
	fail(DowngradeProjects(ctx, path, control, true))

	fail(store.Read(ctx, func(tx ports.ProjectReadTx) error {
		tu, err := tx.TriggerRecord("trig-unissued")
		fail(err)
		if tu.Receipt.State != "pending" || !tu.LeaseUntil.IsZero() {
			t.Fatalf("expected unissued trigger reset to pending, got %+v", tu)
		}
		ti, err := tx.TriggerRecord("trig-issued")
		fail(err)
		if ti.Receipt.State != "unknown" || !ti.LeaseUntil.IsZero() || ti.Receipt.Reason != string(ports.ErrRequestUnresolved) {
			t.Fatalf("expected issued trigger reset to unknown, got %+v", ti)
		}
		vu, err := tx.VCSIntent("vcs-unissued")
		fail(err)
		if vu.Receipt.State != "pending" || !vu.LeaseUntil.IsZero() {
			t.Fatalf("expected unissued VCS intent reset to pending, got %+v", vu)
		}
		vi, err := tx.VCSIntent("vcs-issued")
		fail(err)
		if vi.Receipt.State != "unknown" || !vi.LeaseUntil.IsZero() || vi.Receipt.Reason != "awaiting_external_receipt" {
			t.Fatalf("expected issued VCS intent reset to unknown, got %+v", vi)
		}
		return nil
	}))
}

func TestCollaborationDeliveryPreviewIntentUpgrade(t *testing.T) {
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
	must(MigrateProjects(ctx, path, "local"))
	store, err := OpenProjects(ctx, path, "local", false)
	must(err)
	app := &application.Projects{Repository: store}
	owner := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	_, err = app.DefaultLocalProject(ctx, owner, []ports.RepoAlias{"demo"})
	must(err)
	const key = ports.RequestKey("old-preview")
	const digest = ports.SHA256("frozen-intent")
	doc := ports.JSONDocument(`{"resource_id":"","task_id":"","node":"","state":"","pending":{"Placement":null,"Repository":{},"Snapshot":"fixture"}}`)
	must(store.Write(ctx, func(tx ports.ProjectWriteTx) error {
		return tx.SaveRequest(owner.Principal, key, digest, doc)
	}))
	must(store.Close())
	must(maintainProjects(ctx, ProjectPath(path), false, func(tx *sql.Tx, _ int) error {
		if _, err := tx.ExecContext(ctx, "DROP TABLE collab_resource_pending"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE collab_meta SET version=4"); err != nil {
			return err
		}
		return setVersion(ctx, tx, 4)
	}))
	if _, err := OpenProjects(ctx, path, "local", false); !record.Is(err, ports.ErrUnsupportedVersion) {
		t.Fatalf("v4 must migrate explicitly: %v", err)
	}
	must(MigrateProjects(ctx, path, "local"))
	store, err = OpenProjects(ctx, path, "local", false)
	must(err)
	defer store.Close()
	must(DrainProjects(ctx, path, "local"))
	if err := DowngradeProjects(ctx, path, "local", false); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("historical preview was not fenced: %v", err)
	}
	must(store.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		got, err := tx.Request(owner.Principal, key, digest)
		if err != nil {
			return err
		}
		if string(got) != string(doc) {
			t.Fatalf("migration modified the original intent: %s", got)
		}
		return tx.SettleRequest(owner.Principal, key, digest, ports.JSONDocument(`{"resource_id":"","task_id":"","node":"","state":"stopped"}`))
	}))
	must(DowngradeProjects(ctx, path, "local", false))
}

func TestCollaborationDeliveryStandaloneRepairIndexUpgrade(t *testing.T) {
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
	must(MigrateProjects(ctx, path, "local"))
	store, err := OpenProjects(ctx, path, "local", false)
	must(err)
	app := &application.Projects{Repository: store}
	owner := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	project, err := app.DefaultLocalProject(ctx, owner, []ports.RepoAlias{"demo"})
	must(err)
	completed, err := app.CreateIssue(ctx, owner, ports.CreateIssue{Project: project.ID, Key: "completed", Title: "Repaired", Objective: "Preserve the receipt"})
	must(err)
	pending, err := app.CreateIssue(ctx, owner, ports.CreateIssue{Project: project.ID, Key: "pending", Title: "Pending", Objective: "Preserve the approval"})
	must(err)
	run := ports.RunID("run-00000000000000000000000000000001")
	must(store.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.PutWorkflow(completed.ID, ports.IssueWorkflow{Repair: &ports.IssueRepair{
			Standalone: true, ApplyKey: "approved-completed", Resume: &ports.TeamRepairResume{InputRevision: 1, Run: &run},
		}}); err != nil {
			return err
		}
		return tx.PutWorkflow(pending.ID, ports.IssueWorkflow{Repair: &ports.IssueRepair{Standalone: true, ApplyKey: "approved-pending"}})
	}))
	must(store.Close())
	must(maintainProjects(ctx, ProjectPath(path), false, func(tx *sql.Tx, _ int) error {
		if _, err := tx.ExecContext(ctx, "UPDATE collab_issue_workflow SET repair_pending=1 WHERE issue=?", completed.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE collab_meta SET version=3"); err != nil {
			return err
		}
		return setVersion(ctx, tx, 3)
	}))
	if _, err := OpenProjects(ctx, path, "local", false); !record.Is(err, ports.ErrUnsupportedVersion) {
		t.Fatalf("implicit v3 upgrade: %v", err)
	}
	must(MigrateProjects(ctx, path, "local"))
	store, err = OpenProjects(ctx, path, "local", false)
	must(err)
	defer store.Close()
	must(store.Read(ctx, func(tx ports.ProjectReadTx) error {
		flow, err := tx.Workflow(completed.ID)
		if err != nil {
			return err
		}
		if flow == nil || flow.Repair.Resume == nil || *flow.Repair.Resume.Run != run || flow.Repair.AwaitingReceipt() {
			t.Fatalf("lost completed receipt: %+v", flow)
		}
		return nil
	}))
	must(DrainProjects(ctx, path, "local"))
	if err := DowngradeProjects(ctx, path, "local", false); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("a genuine pending approval must keep drain fenced: %v", err)
	}
	must(store.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		flow, err := tx.Workflow(pending.ID)
		if err != nil {
			return err
		}
		flow.Repair.Cancelled = true
		return tx.PutWorkflow(pending.ID, *flow)
	}))
	must(DowngradeProjects(ctx, path, "local", false))
}
