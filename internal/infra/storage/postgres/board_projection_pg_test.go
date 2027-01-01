package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

type boardTestRow func(...any) error

func (r boardTestRow) Scan(dest ...any) error { return r(dest...) }

type boardTestTx struct {
	pgx.Tx
	query func(string, ...any) pgx.Row
}

func (tx boardTestTx) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	return tx.query(query, args...)
}

func TestBoardReceiptClockRejectsEventsAfterSourceSample(t *testing.T) {
	source := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	future := source.Add(time.Second)
	sample := ports.BoardObservation{StageSince: &future, Questions: []ports.BoardQuestion{
		{OpenedAt: &source}, {OpenedAt: &future},
	}}
	got := record.BoardSamplesOnReceiptClock([]ports.BoardObservation{sample}, source, source.Add(15*time.Second))[0]
	if got.StageSince != nil || !record.Equal(got.Questions[0].OpenedAt, &source) || got.Questions[1].OpenedAt != nil ||
		!record.Equal(sample.Questions[1].OpenedAt, &future) {
		t.Fatalf("unexpected source event timestamps: %+v", got)
	}
}

func TestBoardPostgresHeartbeatAdmission(t *testing.T) {
	s, ctx := testAuthority(t)
	const id = ports.TaskID("task-00000000000000000000000000000001")
	const local = ports.TaskID("task-00000000000000000000000000000002")
	a := fixtureAdmission("heartbeat-clock", id)
	a.Frozen.Placement.LocalTaskID = local
	if _, err := s.AdmitCommand(ctx, a); err != nil {
		t.Fatal(err)
	}
	run := ports.RunID("run-00000000000000000000000000000001")
	if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET
		snapshot=jsonb_build_object('execution',jsonb_build_object('run_id',$1::text)) WHERE task_id=$2`, run, id); err != nil {
		t.Fatal(err)
	}
	var at time.Time
	if err := s.Pool.QueryRow(ctx, `UPDATE ato_cluster.nodes SET capabilities=
		capabilities || jsonb_build_object('ato_observed_at',clock_timestamp()-interval '2 minutes')
		WHERE node_id='node' RETURNING clock_timestamp()`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	binding := a.Frozen.Placement.Node
	stage, opened := at.Add(-5*time.Minute), at.Add(-3*time.Minute)
	var lastReceipt time.Time
	for _, tc := range []struct {
		skew   time.Duration
		accept bool
	}{
		{skew: -85 * time.Second, accept: true},
		{skew: 3 * time.Hour},
		{skew: 85 * time.Second, accept: true},
		{skew: -3 * time.Hour},
	} {
		source := at.Add(tc.skew)
		workerAt := source.Add(-time.Minute)
		o := ports.NodeObservation{Binding: binding, Capacity: 1, Repositories: []ports.RepoAlias{"fixture"}, ObservedAt: &source,
			Board: []ports.BoardObservation{{
				ExecutionBinding: ports.ExecutionBinding{TaskID: local, RunID: &run},
				Revision:         1, Cursor: 1, ExecutionCount: 1, ActiveWorkerAt: &workerAt, StageSince: &stage,
				Questions: []ports.BoardQuestion{{OpenedAt: &opened}},
			}}}
		if err := s.RecordNodeHeartbeat(ctx, o); err != nil {
			t.Fatal(err)
		}
		var heartbeat, observed, previousSource time.Time
		var sample ports.BoardObservation
		if err := s.Pool.QueryRow(ctx, `SELECT n.heartbeat,b.observed_at,(n.capabilities->>'ato_observed_at')::timestamptz,b.sample
			FROM ato_cluster.nodes n JOIN ato_cluster.board_observation b ON b.node_id=n.node_id WHERE b.task_id=$1`,
			id).Scan(&heartbeat, &observed, &previousSource, &sample); err != nil {
			t.Fatal(err)
		}
		if !heartbeat.Equal(observed) || sample.ActiveWorkerAt == nil || observed.Sub(*sample.ActiveWorkerAt) != time.Minute ||
			sample.StageSince == nil || !sample.StageSince.Equal(stage) || len(sample.Questions) != 1 ||
			sample.Questions[0].OpenedAt == nil || !sample.Questions[0].OpenedAt.Equal(opened) {
			t.Fatalf("invalid PostgreSQL board observation: heartbeat=%s observed=%s sample=%+v", heartbeat, observed, sample)
		}
		if tc.accept {
			if !heartbeat.After(lastReceipt) || !previousSource.Equal(source) {
				t.Fatalf("heartbeat with skew %s did not advance receipt and source", tc.skew)
			}
		} else if !heartbeat.Equal(lastReceipt) {
			t.Fatalf("heartbeat with skew %s advanced receipt", tc.skew)
		}
		lastReceipt = heartbeat
	}
}

func TestBoardPostgresMigrationAddsIndexToExistingV8(t *testing.T) {
	s, ctx := testAuthority(t)
	exec := func(query string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	// Build the true schema-8 boundary: no ledger relations exist.
	// This authority is private to the disposable PostgreSQL fixture.
	exec(`DROP TABLE ato_cluster.budget_recheck, ato_cluster.budget_delivery, ato_cluster.budget_contract, ato_cluster.budget_receipt,
        ato_cluster.budget_repair,ato_cluster.budget_grant,ato_cluster.budget_issue,ato_cluster.budget_event,ato_cluster.budget_action,
        ato_cluster.budget_preparation,ato_cluster.budget_dimension,ato_cluster.budget_member,ato_cluster.budget_group`)
	exec("UPDATE ato_cluster.meta SET version=8 WHERE singleton")
	exec("DROP INDEX ato_cluster.workflow_commands_workflow_seq")
	if _, err := s.Migrate(ctx, true); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("expected busy without draining: %v", err)
	}
	exec("UPDATE ato_cluster.meta SET draining=true WHERE singleton")
	if _, err := s.Migrate(ctx, true); err != nil {
		t.Fatalf("index repair while drained and quiescent: %v", err)
	}
	var count int
	if err := s.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ato_cluster.budget_group)+(SELECT count(*) FROM ato_cluster.budget_issue)+(SELECT count(*) FROM ato_cluster.budget_delivery)`).Scan(&count); err != nil || count != 0 {
		t.Fatal(err, count)
	}
	exec("UPDATE ato_cluster.meta SET draining=false WHERE singleton")
	if _, err := s.Migrate(ctx, true); err != nil {
		t.Fatalf("migration should be a no-op with the index installed: %v", err)
	}
	var version int
	var indexed bool
	if err := s.Pool.QueryRow(ctx, `SELECT version,to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL
		FROM ato_cluster.meta WHERE singleton`).Scan(&version, &indexed); err != nil || version != ports.PGSchemaVersion || !indexed {
		t.Fatalf("index migration: version=%d index=%v err=%v", version, indexed, err)
	}
}

func completeMigrationFixtureTask(t *testing.T, ctx context.Context, s *Store, id ports.TaskID) {
	t.Helper()
	// Set up settled historical rows even where the schema predates the current store API.
	_, err := s.Pool.Exec(ctx, `WITH settled AS (
		UPDATE ato_cluster.commands SET state=$2 WHERE task_id=$1
	) UPDATE ato_cluster.tasks SET status='completed',reserved=false,lease_until=NULL WHERE task_id=$1`,
		id, ports.CommandAcknowledged)
	if err != nil {
		t.Fatal(err)
	}
}

func TestInterventionNoticeStallReceiptClock(t *testing.T) {
	receipt := time.Now().UTC()
	source := receipt.Add(40 * time.Second)
	stall := &ports.StallObservation{
		AlertID: "alert-00000000000000000000000000000001", ObservedAt: source.Add(-time.Minute),
		ExpiresAt: source.Add(time.Minute),
	}
	sample := ports.BoardObservation{RunActive: true, Activity: "quiet", Stall: stall}
	got := record.BoardSamplesOnReceiptClock([]ports.BoardObservation{sample}, source, receipt)[0].Stall
	if got == nil || !got.ObservedAt.Equal(receipt.Add(-time.Minute)) || !got.ExpiresAt.Equal(receipt.Add(time.Minute)) ||
		!sample.Stall.ObservedAt.Equal(source.Add(-time.Minute)) {
		t.Fatalf("clock normalization changed stall age or the source sample: %+v", got)
	}
	if stale := record.BoardSamplesOnReceiptClock([]ports.BoardObservation{sample}, source.Add(2*time.Minute), receipt)[0]; stale.Stall != nil {
		t.Fatalf("a new heartbeat refreshed stale stall evidence: %+v", stale)
	}
	if active := record.BoardSamplesOnReceiptClock([]ports.BoardObservation{{RunActive: true, Activity: "progressing", Stall: stall}}, source, receipt)[0]; active.Stall != nil {
		t.Fatalf("an active phase retained a stale stall: %+v", active)
	}
}
