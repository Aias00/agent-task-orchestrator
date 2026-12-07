package postgres

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type boardTestRow func(...any) error

func (r boardTestRow) Scan(dest ...any) error { return r(dest...) }

type boardTestTx struct {
	pgx.Tx
	query func(string, ...any) pgx.Row
	exec  func(string, ...any)
}

func (tx boardTestTx) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	return tx.query(query, args...)
}

func (tx boardTestTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	tx.exec(query, args...)
	return pgconn.CommandTag{}, nil
}

func TestBoardHeartbeatUsesReceiptClock(t *testing.T) {
	firstReceipt := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		skew   time.Duration
		accept bool
	}{
		{name: "slow clock boundary", skew: -90 * time.Second, accept: true},
		{name: "fast clock boundary", skew: 90 * time.Second, accept: true},
		{name: "delayed heartbeat", skew: -4 * time.Hour},
		{name: "far future heartbeat", skew: 4 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := firstReceipt
			observed := receipt.Add(tc.skew)
			stageAt, questionAt := observed.Add(-5*time.Minute), observed.Add(-3*time.Minute)
			workerAt, diffAt := observed.Add(-time.Minute), observed.Add(-2*time.Minute)
			run := ports.RunID("run-00000000000000000000000000000001")
			sample := ports.BoardObservation{
				ExecutionBinding: ports.ExecutionBinding{TaskID: "task-00000000000000000000000000000001", RunID: &run},
				Revision:         3, Cursor: 7, ExecutionCount: 1,
				ActiveWorkerAt: &workerAt, DiffUnavailableAt: &diffAt, StageSince: &stageAt,
				Questions: []ports.BoardQuestion{{OpenedAt: &questionAt}},
			}
			o := ports.NodeObservation{ObservedAt: &observed, Board: []ports.BoardObservation{sample},
				Binding: ports.NodeBinding{Node: "node", Instance: "instance"}}
			var inserts int
			var lastSource time.Time
			tx := boardTestTx{
				query: func(query string, args ...any) pgx.Row {
					if !strings.Contains(query, "SELECT clock_timestamp() AS at") ||
						!strings.Contains(query, "SET heartbeat=receipt.at") ||
						!strings.Contains(query, "RETURNING heartbeat") ||
						!strings.Contains(query, "(capabilities->>'ato_observed_at')::timestamptz<$2") ||
						!strings.Contains(query, "BETWEEN receipt.at-interval '90 seconds' AND receipt.at+interval '90 seconds'") ||
						args[2] != o.Binding.Node {
						t.Fatalf("heartbeat lost its receipt clock, admission bound or ordering: %s %v", query, args)
					}
					return boardTestRow(func(dst ...any) error {
						at := args[1].(time.Time)
						skew := at.Sub(receipt)
						if skew < -90*time.Second || skew > 90*time.Second || !at.After(lastSource) {
							return pgx.ErrNoRows
						}
						lastSource = at
						*dst[0].(*time.Time) = receipt
						return nil
					})
				},
				exec: func(query string, args ...any) {
					inserts++
					if args[0] != o.Binding.Node || args[1] != o.Binding.Instance || args[2] != receipt ||
						!strings.Contains(query, "coalesce(prior.generation,-1)<coalesce(excluded.generation,-1)") ||
						!strings.Contains(query, "(prior.cursor,prior.source_revision)<=(excluded.cursor,excluded.source_revision)") {
						t.Fatalf("board insert lost its receipt clock or tuple fence: %s %v", query, args)
					}
					var saved []ports.BoardObservation
					if err := json.Unmarshal([]byte(args[3].(string)), &saved); err != nil || len(saved) != 1 {
						t.Fatalf("invalid saved sample: %+v %v", saved, err)
					}
					got := saved[0]
					offset := receipt.Sub(observed)
					if !record.Equal(got.ActiveWorkerAt, new(workerAt.Add(offset))) ||
						!record.Equal(got.DiffUnavailableAt, new(diffAt.Add(offset))) {
						t.Fatalf("node skew changed relative sample ages: %+v", got)
					}
					if !record.Equal(got.StageSince, &stageAt) || !record.Equal(got.Questions[0].OpenedAt, &questionAt) {
						t.Fatalf("heartbeat latency changed event times: %+v", got)
					}
				},
			}
			var s Store
			publish := func(want int) {
				t.Helper()
				if err := s.saveHeartbeat(t.Context(), tx, o); err != nil || inserts != want {
					t.Fatalf("heartbeat sample writes=%d, want %d, err=%v", inserts, want, err)
				}
			}
			if !tc.accept {
				publish(0)
				if !lastSource.IsZero() {
					t.Fatal("rejected heartbeat advanced the source clock")
				}
				observed = receipt
				stageAt, questionAt = observed.Add(-5*time.Minute), observed.Add(-3*time.Minute)
				workerAt, diffAt = observed.Add(-time.Minute), observed.Add(-2*time.Minute)
				publish(1)
				return
			}
			publish(1)
			publish(1)
			// A second heartbeat carries the same stage and question with different transport latency.
			receipt = firstReceipt.Add(time.Minute)
			observed = receipt.Add(tc.skew / 2)
			publish(2)
			observed = observed.Add(-time.Second)
			publish(2)
			if !record.Equal(o.Board[0].ActiveWorkerAt, &workerAt) || !record.Equal(o.Board[0].DiffUnavailableAt, &diffAt) {
				t.Fatal("ingest mutated the node payload")
			}
		})
	}
}

func TestBoardReceiptClockRejectsEventsAfterSourceSample(t *testing.T) {
	source := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	future := source.Add(time.Second)
	sample := ports.BoardObservation{StageSince: &future, Questions: []ports.BoardQuestion{
		{OpenedAt: &source}, {OpenedAt: &future},
	}}
	got := boardSamplesOnReceiptClock([]ports.BoardObservation{sample}, source, source.Add(15*time.Second))[0]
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

func TestBoardMigrationInstallsWorkflowCommandIndex(t *testing.T) {
	const current = ports.PGSchemaVersion
	for _, tc := range []struct {
		name    string
		version int
		indexed bool
		busy    bool
		want    []string
	}{
		{name: "busy legacy upgrade", version: 4, busy: true, want: []string{"parent", "quiescence"}},
		{name: "legacy upgrade", version: 4, want: []string{"parent", "quiescence", "inputs", "runtime", "board", "notifications", "version"}},
		{name: "v6 upgrade", version: 6, want: []string{"parent", "board", "notifications", "version"}},
		{name: "v7 upgrade", version: 7, want: []string{"parent", "board", "notifications", "version"}},
		{name: "already indexed", version: current, indexed: true, want: []string{"index"}},
		{name: "v8 missing index", version: current, want: []string{"index", "parent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []string
			tx := boardTestTx{
				query: func(query string, args ...any) pgx.Row {
					var value bool
					switch {
					case query == "SELECT to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL":
						steps, value = append(steps, "index"), tc.indexed
					case strings.HasPrefix(query, "SELECT EXISTS("):
						steps, value = append(steps, "quiescence"), tc.busy
						if len(args) != 1 || args[0] != false ||
							!strings.Contains(query, "workflow_commands WHERE state IN ('pending','executing','unknown')") {
							t.Fatalf("wrong quiescence fence: %s %v", query, args)
						}
					default:
						t.Fatalf("unexpected query: %s", query)
					}
					return boardTestRow(func(dst ...any) error {
						*dst[0].(*bool) = value
						return nil
					})
				},
				exec: func(query string, args ...any) {
					switch query {
					case parentDDL:
						steps = append(steps, "parent")
						if !strings.Contains(query, "CREATE INDEX IF NOT EXISTS workflow_commands_workflow_seq ON ato_cluster.workflow_commands(workflow_id, seq)") {
							t.Fatal("workflow command sequence index is missing")
						}
					case inputsDDL:
						steps = append(steps, "inputs")
					case runtimeDDL:
						steps = append(steps, "runtime")
					case executionBoardDDL:
						steps = append(steps, "board")
					case record.PostgresNotificationSQL(record.BoardNotificationDDL):
						steps = append(steps, "notifications")
					case "UPDATE ato_cluster.meta SET version=$1 WHERE singleton":
						steps = append(steps, "version")
						if len(args) != 1 || args[0] != current {
							t.Fatalf("wrong migration version: %v", args)
						}
					default:
						t.Fatalf("unexpected execution: %s", query)
					}
				},
			}
			err := migrateSchema(t.Context(), tx, tc.version)
			if !slices.Equal(steps, tc.want) || err != nil && !record.Is(err, ports.ErrBusy) || (err != nil) != tc.busy {
				t.Fatalf("wrong migration decision: steps=%v, want %v, err=%v", steps, tc.want, err)
			}
		})
	}
}

func TestBoardPostgresMigrationAddsIndexToExistingV8(t *testing.T) {
	s, ctx := testAuthority(t)
	if _, err := s.Pool.Exec(ctx, "DROP INDEX ato_cluster.workflow_commands_workflow_seq"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Migrate(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Migrate(ctx, true); err != nil {
		t.Fatalf("migration should be a no-op with the index installed: %v", err)
	}
	var version int
	var indexed bool
	if err := s.Pool.QueryRow(ctx, `SELECT version,to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL
		FROM ato_cluster.meta WHERE singleton`).Scan(&version, &indexed); err != nil || version != 8 || !indexed {
		t.Fatalf("index migration: version=%d index=%v err=%v", version, indexed, err)
	}
}

func TestBoardPostgresMigrationPreservesExistingTask(t *testing.T) {
	s, ctx := testAuthority(t)
	id := ports.TaskID("task-00000000000000000000000000000001")
	if _, err := s.AdmitCommand(ctx, fixtureAdmission("pending-before-migration", id)); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec("DROP TRIGGER board_task_update_time ON ato_cluster.tasks")
	exec("ALTER TABLE ato_cluster.tasks DROP COLUMN task_updated_at")
	exec("DROP INDEX ato_cluster.workflow_commands_workflow_seq")
	exec("TRUNCATE ato_cluster.board_authority_phase")
	exec("UPDATE ato_cluster.meta SET version=7,draining=false")

	if health, err := s.Migrate(ctx, true); err != nil || health.Schema == nil || *health.Schema != ports.PGSchemaVersion {
		t.Fatalf("upgrade failed: %+v %v", health, err)
	}
	var indexed, hasPhase, taskTimeMissing bool
	if err := s.Pool.QueryRow(ctx, `SELECT to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL,
		EXISTS(SELECT 1 FROM ato_cluster.board_authority_phase WHERE task_id=$1),
		task_updated_at IS NULL FROM ato_cluster.tasks WHERE task_id=$1`, id).
		Scan(&indexed, &hasPhase, &taskTimeMissing); err != nil || !indexed || hasPhase || !taskTimeMissing {
		t.Fatalf("unexpected migration result: index=%v phase=%v task update time missing=%v err=%v", indexed, hasPhase, taskTimeMissing, err)
	}
}
