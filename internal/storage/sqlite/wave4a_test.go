package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestBoardProductHandlesNilWorktreeMissingAndNullManifest(t *testing.T) {
	s, ctx, taskRec := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000011")
	productID := ports.ProductID("product-" + strings.Repeat("a", 64))
	productJSON, err := json.Marshal(ports.Product{
		ID:   productID,
		Base: taskRec.Spec.Base,
		Run:  ports.RunBinding{RunID: run},
	})
	if err != nil {
		t.Fatal(err)
	}
	gen := ports.Generation(0)

	// (a) Child task with product_json and nil worktree must not panic or error.
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,settled_at,created_at) VALUES(?,?,'initial','settled','completed',?,?)",
			run, fixtureTask, record.Now(), record.Now()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE tasks SET origin_kind='child_task',active_run_id=?,product_json=?,worktree_path=NULL,worktree_state='removed' WHERE id=?",
			run, string(productJSON), fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sample := ports.BoardObservation{ExecutionBinding: ports.ExecutionBinding{TaskID: fixtureTask, RunID: &run, Generation: &gen}}
	if err := s.read(ctx, func(tx *sql.Tx) error {
		return s.boardProduct(ctx, tx, &sample)
	}); err != nil || sample.Product != nil {
		t.Fatalf("nil worktree failed: err=%v product=%+v", err, sample.Product)
	}

	// (b) Worktree present without dependency_manifest row (sql.ErrNoRows) leaves Product nil without failing batch.
	wtPath := filepath.Join(t.TempDir(), "wt")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE tasks SET worktree_path=?,worktree_state='present' WHERE id=?", wtPath, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.read(ctx, func(tx *sql.Tx) error {
		return s.boardProduct(ctx, tx, &sample)
	}); err != nil || sample.Product != nil {
		t.Fatalf("missing dependency_manifest failed: err=%v product=%+v", err, sample.Product)
	}

	// (c) dependency_manifest event with NULL input_digest succeeds cleanly via full BoardObservations batch.
	detail, err := json.Marshal(map[string]any{
		"version":      1,
		"producer":     "parent_admission",
		"generation":   0,
		"spec_sha256":  taskRec.Spec.Digest,
		"worktree":     wtPath,
		"repo_key":     taskRec.Summary.Task.Repository.Key,
		"repo_root":    taskRec.Summary.Task.Repository.Root,
		"input_digest": nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'dependency_manifest',?,?)",
			fixtureTask, run, string(detail), record.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	samples, err := s.BoardObservations(ctx, "")
	if err != nil || len(samples) != 1 || samples[0].Product != nil {
		t.Fatalf("NULL input_digest broke BoardObservations batch: samples=%+v err=%v", samples, err)
	}
}

func TestApplyChecksKeepsManualPendingInputSHAInSync(t *testing.T) {
	run := ports.RunID("run-00000000000000000000000000000022")
	prodID := ports.ProductID("product-" + strings.Repeat("b", 64))
	inputSHA := ports.SHA256(strings.Repeat("c", 64))
	base := ports.GitOID(strings.Repeat("d", 40))
	rev := ports.Revision(1)
	specDoc := json.RawMessage(`{"acceptance":[{"id":"cmd","type":"command","command":"true"},{"id":"human","type":"manual","prompt":"approve"}]}`)

	for _, tc := range []struct {
		name    string
		state   ports.TaskState
		blocker string
	}{
		{"completed_manual", "completed", ""},
		{"blocked_manual_required", "blocked", "MANUAL_REQUIRED"},
		{"awaiting_acceptance", "awaiting_acceptance", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := ports.TaskRecord{
				Summary: ports.TaskSummary{
					Task:  ports.TaskBinding{ID: fixtureTask, Kind: ports.StandaloneTask},
					State: tc.state,
				},
				Spec: ports.FrozenSpec{
					Document: specDoc,
					Digest:   ports.SHA256(strings.Repeat("e", 64)),
					Base:     base,
					Contract: ports.WorkerContract{Acceptance: []ports.Criterion{
						{ID: "cmd", Kind: ports.CommandCriterion},
						{ID: "human", Kind: ports.ManualCriterion},
					}},
				},
				Product: &ports.Product{
					ID:          prodID,
					Base:        base,
					Run:         ports.RunBinding{RunID: run, Task: ports.TaskBinding{ID: fixtureTask}},
					InputSHA256: nil, // Legacy product record without input_sha256.
				},
			}
			if tc.blocker != "" {
				b := ports.ErrorCode(tc.blocker)
				rec.Summary.Blocker = &b
			}
			facts := execution.StandaloneExecutionPhaseFacts(rec, &run)
			if facts.ManualPending == nil {
				t.Fatalf("expected ManualPending to be populated for %s", tc.name)
			}
			facts.Technical = execution.ExecutionTechnicalContract(rec.Spec)

			var chk boardCheck
			chk.At = 100
			chk.Event = 10
			chk.LastDispatch = 5
			chk.Receipt.Passed = true
			chk.Receipt.Attempt = 1
			chk.Receipt.Product = prodID
			chk.Receipt.Input = inputSHA
			chk.Receipt.Revision = &rev
			chk.Receipt.Dispatch = 5
			chk.Input = snapshotDocument{Digest: inputSHA, Revision: rev}
			chk.Rows = []struct {
				Criterion string          `json:"criterion"`
				State     string          `json:"state"`
				Receipt   string          `json:"receipt"`
				Base      ports.GitOID    `json:"base"`
				Product   ports.ProductID `json:"product"`
			}{{Criterion: "cmd", State: "passed", Receipt: "rcpt-1", Base: base, Product: prodID}}

			row := boardLocalRow{taskRow: taskRow{TaskRecord: rec}, check: chk}
			row.applyChecks(&facts)

			if facts.InputSHA != inputSHA || facts.ManualPending.InputSHA != inputSHA {
				t.Fatalf("ManualPending.InputSHA drifted: f=%q pending=%q", facts.InputSHA, facts.ManualPending.InputSHA)
			}
			card := execution.ProjectExecutionPhase(fixtureTask, facts)
			if card.DisplayPhase != ports.PhaseAwaitingAcceptance {
				t.Fatalf("state %s projected as %s, want %s", tc.state, card.DisplayPhase, ports.PhaseAwaitingAcceptance)
			}
		})
	}
}

func TestOpenArchiveLocalSupportsCurrentAndLegacySchemas(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ato.db")
	if err := InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	raw, err := connect(path, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	for ver := 5; ver <= ports.LocalSchemaVersion; ver++ {
		if _, err := raw.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(ver)); err != nil {
			t.Fatal(err)
		}
		s, err := OpenArchiveLocal(ctx, path, fixtureCodec{}, nil)
		if err != nil {
			t.Fatalf("schema %d rejected by OpenArchiveLocal: %v", ver, err)
		}
		_ = s.Close()
	}
	for _, ver := range []int{4, ports.LocalSchemaVersion + 1} {
		if _, err := raw.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(ver)); err != nil {
			t.Fatal(err)
		}
		if s, err := OpenArchiveLocal(ctx, path, fixtureCodec{}, nil); !record.Is(err, ports.ErrLocalSchemaMismatch) {
			if s != nil {
				_ = s.Close()
			}
			t.Fatalf("schema %d unexpectedly accepted: %v", ver, err)
		}
	}
}

func TestDrainLegacyLocalUpgradesV6AndRollsBackToV6(t *testing.T) {
	for _, source := range []int{7, ports.LocalSchemaVersion} {
		t.Run(strconv.Itoa(source), func(t *testing.T) {
			checkNotificationRollback(t, source)
		})
	}
}

func checkNotificationRollback(t *testing.T, source int) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ato.db")
	if err := InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	raw, err := connect(path, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	// Drain v6 without changing schema version, then migrate to the current schema.
	if _, err := raw.ExecContext(ctx, "PRAGMA user_version=6; DELETE FROM runtime_maintenance"); err != nil {
		t.Fatal(err)
	}
	if err := DrainLegacyLocal(ctx, path, "v6-operator"); err != nil {
		t.Fatalf("DrainLegacyLocal rejected schema 6: %v", err)
	}
	var schema int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != 6 {
		t.Fatalf("schema=%d err=%v, want 6", schema, err)
	}
	if ver, err := MigrateLocal(ctx, path, ports.NotificationUpgrade); err != nil || ver != ports.LocalSchemaVersion {
		t.Fatalf("migrate from v6: got %d, want %d: %v", ver, ports.LocalSchemaVersion, err)
	}

	// Seed notification_outbox pending, uncertain, and sent rows.
	if _, err := raw.ExecContext(ctx, `
		INSERT INTO notification_routes(id,owner,root_id,task_id,channel,target,events,revoked)
		VALUES('route-1','alice','task-1','task-1','feishu','t/a/oc_1','["completed"]',false);
		INSERT INTO notification_outbox(id,route_id,event,state,attempt,receipt) VALUES
		('del-pending','route-1','{}','pending','',''),
		('del-uncertain','route-1','{}','uncertain','claim-1',''),
		('del-sent','route-1','{}','sent','claim-2','om_123');
	`); err != nil {
		t.Fatal(err)
	}

	// Exercise the historical and current schema markers on the same outbox layout.
	if _, err := raw.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(source)); err != nil {
		t.Fatal(err)
	}
	ver, err := MigrateLocal(ctx, path, ports.NotificationRollback)
	if err != nil || ver != 6 {
		t.Fatalf("rollback from v%d: got %d, want 6: %v", source, ver, err)
	}
	if ver2, err := MigrateLocal(ctx, path, ports.NotificationRollback); err != nil || ver2 != 6 {
		t.Fatalf("idempotent rollback at v6 failed: ver=%d err=%v", ver2, err)
	}
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != 6 {
		t.Fatalf("post-rollback schema=%d err=%v, want 6", schema, err)
	}

	// Legacy insert trigger preserved for v6.
	var trigCount int
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='trigger' AND name='notifications_legacy_insert'").Scan(&trigCount); err != nil || trigCount != 1 {
		t.Fatalf("notifications_legacy_insert trigger count after rollback: %d (%v)", trigCount, err)
	}

	// Outbox pending cancelled; uncertain and sent preserved.
	states := map[string]string{}
	rows, err := raw.QueryContext(ctx, "SELECT id,state FROM notification_outbox")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			t.Fatal(err)
		}
		states[id] = st
	}
	if states["del-pending"] != "cancelled" || states["del-uncertain"] != "uncertain" || states["del-sent"] != "sent" {
		t.Fatalf("unexpected outbox states after rollback: %+v", states)
	}
}
