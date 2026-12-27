package sqlite

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func projectDBPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	return filepath.Join(dir, "tasks.db")
}

func TestProjectCoreFaultRollsBackIssueOutboxAndJournal(t *testing.T) {
	ctx := t.Context()
	path := projectDBPath(t)
	must(t, MigrateProjects(ctx, path, "fault"))
	store, err := OpenProjects(ctx, path, "fault", false)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	app := &application.Projects{Repository: store}
	op := ports.Caller{Principal: "@local", Origin: ports.OriginCLI, Authority: ports.LocalAuthority}
	p, err := app.DefaultLocalProject(ctx, op, []ports.RepoAlias{"demo"})
	must(t, err)
	issue, err := app.CreateIssue(ctx, op, ports.CreateIssue{Key: "issue", Project: p.ID, Title: "Fault", Objective: "Check atomicity"})
	must(t, err)
	_, err = store.db.writer.ExecContext(ctx, `CREATE TRIGGER collab_fixture_fault BEFORE INSERT ON collab_requests
		WHEN NEW.request_key='queue' BEGIN SELECT RAISE(ABORT, 'synthetic fault'); END`)
	must(t, err)
	q := ports.QueueIssueDispatch{IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "queue", Expected: 1},
		Repository: "demo", Spec: ports.JSONDocument(`{"objective":"migrate"}`), Purpose: "delivery"}
	if _, err := app.QueueIssueDispatch(ctx, op, q); err == nil {
		t.Fatal("fixture failed to interrupt collaboration commit")
	}
	current, err := app.AuthorizeIssue(ctx, op, issue.ID, ports.IssueRead)
	must(t, err)
	if current.Revision != 1 {
		t.Fatalf("issue revision advanced without committed intent: %+v", current)
	}
	pending, err := app.ReadyProjectDispatches(ctx, 10)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("fault leaked pending dispatch: %v", pending)
	}
	timeline, err := app.IssueTimeline(ctx, op, issue.ID, "", 10)
	must(t, err)
	if len(timeline.Items) != 1 {
		t.Fatalf("fault leaked event: %+v", timeline)
	}
	_, err = store.db.writer.ExecContext(ctx, "DROP TRIGGER collab_fixture_fault")
	must(t, err)
	queued, err := app.QueueIssueDispatch(ctx, op, q)
	must(t, err)
	pending, err = app.ReadyProjectDispatches(ctx, 10)
	must(t, err)
	if len(pending) != 1 || pending[0] != queued.ID {
		t.Fatalf("same key could not recover the rolled back action: %v", pending)
	}
}

func TestIssueWorkbenchSavesExecutionView(t *testing.T) {
	ctx := t.Context()
	taskDB := projectDBPath(t)
	must(t, MigrateProjects(ctx, taskDB, "local"))
	s, err := OpenProjects(ctx, taskDB, "local", false)
	must(t, err)
	defer s.Close()
	a := application.Projects{Repository: s}
	op := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	project, err := a.DefaultLocalProject(ctx, op, []ports.RepoAlias{"demo"})
	must(t, err)
	v, err := a.SaveView(ctx, op, "view-create", ports.SavedIssueView{Project: project.ID, Name: "Board", Layout: "board"})
	if err != nil || v.Revision != 1 {
		t.Fatalf("save board view: %+v %v", v, err)
	}
	saved, err := a.Views(ctx, op, v.Project, "", 10)
	if err != nil || len(saved.Items) != 1 || saved.Items[0].Execution != nil {
		t.Fatalf("read board view: %+v %v", saved, err)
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

func TestProjectsDisabledResetsExpiredInFlightTriggersAndVCS(t *testing.T) {
	ctx := t.Context()
	path := projectDBPath(t)
	const control = "drain-reset"
	fail := func(err error) {
		t.Helper()
		must(t, err)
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
	tx, err := store.db.writer.BeginTx(ctx, nil)
	fail(err)
	defer tx.Rollback()
	seedTriggerVersion(t, tx, ports.TriggerVersion{
		Rule: ports.TriggerRule{Project: p.ID, ID: "r1", Version: 1},
	})
	seedTriggerRecord(t, tx, ports.TriggerRecord{
		Receipt:    ports.TriggerReceipt{ID: "trig-unissued", Project: p.ID, Rule: "r1", Version: 1, State: "in_flight", At: expired},
		LeaseUntil: expired,
		Issued:     false,
	})
	seedTriggerRecord(t, tx, ports.TriggerRecord{
		Receipt:    ports.TriggerReceipt{ID: "trig-issued", Project: p.ID, Rule: "r1", Version: 1, State: "in_flight", At: expired},
		LeaseUntil: expired,
		Issued:     true,
	})
	seedVCSIntent(t, tx, ports.VCSIntent{
		Receipt:    ports.VCSReceipt{ID: "vcs-unissued", Subject: ports.VCSSubject{Project: p.ID, Issue: issue.ID}, State: "in_flight"},
		LeaseUntil: expired,
		Issued:     false,
	})
	seedVCSIntent(t, tx, ports.VCSIntent{
		Receipt:    ports.VCSReceipt{ID: "vcs-issued", Subject: ports.VCSSubject{Project: p.ID, Issue: issue.ID}, State: "in_flight"},
		LeaseUntil: expired,
		Issued:     true,
	})
	fail(tx.Commit())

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

func seedTriggerVersion(t *testing.T, db *sql.Tx, value ports.TriggerVersion) {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO collab_trigger_versions(project,rule,version,document) VALUES(?,?,?,?)`,
		value.Rule.Project, value.Rule.ID, value.Rule.Version, string(doc))
	must(t, err)
}

func seedTriggerRecord(t *testing.T, db *sql.Tx, value ports.TriggerRecord) {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO collab_trigger_deliveries(id,project,rule,version,position,at_ms,recipient,state,lease_until,document)
		VALUES(?,?,?,?,(SELECT COALESCE(MAX(position),0)+1 FROM collab_trigger_deliveries),?,?,?,?,?)`, value.Receipt.ID, value.Receipt.Project,
		value.Receipt.Rule, value.Receipt.Version, value.Receipt.At.UnixMilli(), value.Receipt.Recipient, value.Receipt.State, value.LeaseUntil.UnixMilli(), string(doc))
	must(t, err)
}

func seedVCSIntent(t *testing.T, db *sql.Tx, value ports.VCSIntent) {
	t.Helper()
	doc, err := json.Marshal(value)
	must(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO collab_vcs_intents(id,issue,position,state,lease_until,document,effect_key)
		VALUES(?,?,(SELECT COALESCE(MAX(position),0)+1 FROM collab_vcs_intents),?,?,?,?)`, value.Receipt.ID, value.Receipt.Subject.Issue,
		value.Receipt.State, value.LeaseUntil.UnixMilli(), string(doc), value.EffectKey)
	must(t, err)
}
