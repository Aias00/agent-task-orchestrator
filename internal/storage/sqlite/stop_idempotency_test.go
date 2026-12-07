package sqlite

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	driver "modernc.org/sqlite"
)

type stopLedger struct {
	state       string
	reason      ports.ErrorCode
	revision    ports.Revision
	updatedAt   float64
	stopEvents  int
	childEvents int
}

func readStopLedger(t *testing.T, f r2Fixture) stopLedger {
	t.Helper()
	var saved stopLedger
	err := f.reader.QueryRowContext(f.ctx, `SELECT status, COALESCE(reason,''), revision, updated_at,
		(SELECT COUNT(*) FROM events WHERE task_id=tasks.id AND kind='stop_observed'),
		(SELECT COUNT(*) FROM events WHERE task_id=tasks.id AND kind=?) FROM tasks WHERE id=?`,
		ports.RunChildCleanupEvent, fixtureTask).Scan(&saved.state, &saved.reason, &saved.revision, &saved.updatedAt, &saved.stopEvents, &saved.childEvents)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func requestFixtureStop(t *testing.T, f r2Fixture) ports.StopRequest {
	t.Helper()
	req := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
	if _, err := f.RequestStop(f.ctx, req); err != nil {
		t.Fatal(err)
	}
	return req
}

func TestSettleStopIdempotent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reason  ports.ErrorCode
		process ports.ProcessDisposition
	}{
		{"execution unknown", ports.ErrExecutionUnknown, ports.ProcessUnknown},
		{"cleanup blocked", ports.ErrCleanupBlocked, ports.ProcessUnknown},
		{"stopped", ports.ErrStopped, ports.ProcessExited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			f.claim(t, r2Run)
			if tc.reason == ports.ErrExecutionUnknown {
				f.openChecks(t) // An unresolved dispatch requires recovery.
			}
			req := requestFixtureStop(t, f)
			before := readStopLedger(t, f)
			settle := func(process ports.ProcessDisposition) {
				t.Helper()
				if err := f.SettleStop(f.ctx, req, process); err != nil {
					t.Fatal(err)
				}
			}
			settle(tc.process)
			first := readStopLedger(t, f)
			wantState := "blocked"
			if tc.reason == ports.ErrStopped {
				wantState = "stopped"
			}
			if first.state != wantState || first.reason != tc.reason || first.revision != before.revision+1 || first.stopEvents != before.stopEvents+1 {
				t.Fatalf("first settlement = %+v, before = %+v", first, before)
			}
			for range 3 {
				settle(tc.process)
			}
			if got := readStopLedger(t, f); got != first {
				t.Fatalf("retries changed the ledger from %+v to %+v", first, got)
			}

			if tc.reason == ports.ErrStopped {
				return
			}
			settle(ports.ProcessExited)
			second := readStopLedger(t, f)
			run, err := f.Run(f.ctx, *req.ExpectedRun)
			if err != nil || run.State != ports.RunSettled || second.revision != first.revision+1 || second.stopEvents != first.stopEvents+1 {
				t.Fatalf("confirmed exit: run = %+v (%v), ledger = %+v, first = %+v", run, err, second, first)
			}
			if tc.reason == ports.ErrExecutionUnknown && (second.state != first.state || second.reason != first.reason) ||
				tc.reason == ports.ErrCleanupBlocked && (second.state != "stopped" || second.reason != ports.ErrStopped) {
				t.Fatalf("confirmed exit changed task state incorrectly: %+v", second)
			}
			settle(ports.ProcessExited)
			if got := readStopLedger(t, f); got != second {
				t.Fatalf("settled run replay changed the ledger from %+v to %+v", second, got)
			}
		})
	}
}

func TestSettleStopIdempotentForUnclaimedLaunch(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	if err := f.ReserveRunLaunch(f.ctx, ports.LaunchIntent{Run: f.run.Binding, Spec: f.task.Spec.Digest,
		Token: contract.SHA256([]byte("fixture-launch")), Launcher: ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}}); err != nil {
		t.Fatal(err)
	}
	req := requestFixtureStop(t, f)
	before := readStopLedger(t, f)
	if err := f.SettleStop(f.ctx, req, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	first := readStopLedger(t, f)
	if first.state != "blocked" || first.reason != ports.ErrExecutionUnknown || first.revision != before.revision+1 || first.stopEvents != before.stopEvents+1 {
		t.Fatalf("first unclaimed settlement = %+v, before = %+v", first, before)
	}
	for _, process := range []ports.ProcessDisposition{ports.ProcessExited, ports.ProcessUnknown, ports.ProcessExited} {
		if err := f.SettleStop(f.ctx, req, process); err != nil {
			t.Fatal(err)
		}
	}
	if got := readStopLedger(t, f); got != first {
		t.Fatalf("unclaimed launch replay changed the ledger from %+v to %+v", first, got)
	}
}

func TestReadStopRecoveryTargetTracksReconciliation(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	f.openChecks(t)
	req := requestFixtureStop(t, f)
	if err := f.SettleStop(f.ctx, req, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	checkTarget := func(state ports.TaskState, reason ports.ErrorCode, wantPending bool) {
		t.Helper()
		task, run, pending, err := f.ReadStopRecoveryTarget(f.ctx, req.TaskID)
		if err != nil || task.Summary.State != state || task.Summary.Blocker == nil || *task.Summary.Blocker != reason ||
			run == nil || !run.Stop || run.State != ports.RunSettled || run.Child != nil || run.Binding.RunID != *req.ExpectedRun || pending != wantPending {
			t.Fatalf("recovery target for %s: task = %+v, run = %+v, pending = %t, err = %v", state, task.Summary, run, pending, err)
		}
	}
	checkTarget("blocked", ports.ErrExecutionUnknown, true)
	evidence, err := f.RecoveryEvidence(f.ctx, req.TaskID, *req.ExpectedRun)
	if err != nil {
		t.Fatal(err)
	}
	var recovery recoveryView
	if err := json.Unmarshal(evidence, &recovery); err != nil {
		t.Fatal(err)
	}
	if _, err := f.RecordRecovery(f.ctx, ports.RecoveryResolution{Run: f.run.Binding, Actor: "fixture", Token: recovery.Token,
		Evidence: contract.SHA256([]byte("verified stopped run"))}); err != nil {
		t.Fatal(err)
	}
	checkTarget("stopped", ports.ErrStopped, false)
}

func TestReadStopRecoveryTargetTracksVerificationExit(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	checks, _ := f.openChecks(t)
	child := ports.ProcessIdentity{PID: 9217, Birth: "verification-child"}
	if err := f.RecordChild(f.ctx, f.run.Binding, &child); err != nil {
		t.Fatal(err)
	}
	if err := f.RecordChild(f.ctx, f.run.Binding, nil); err != nil {
		t.Fatal(err)
	}
	// Simulate another executor whose exit can be witnessed after settlement.
	executor := *f.run.Executor
	executor.PID++
	if _, err := f.writer.ExecContext(f.ctx, `UPDATE runs SET pid=? WHERE id=?`, executor.PID, r2Run); err != nil {
		t.Fatal(err)
	}
	req := requestFixtureStop(t, f)
	if err := f.SettleStop(f.ctx, req, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(f.ctx, `WITH RECURSIVE retained(n) AS (
		VALUES(1) UNION ALL SELECT n+1 FROM retained WHERE n<20000
	) INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
		SELECT ?,?,'stop_observed','{"state":"blocked"}',1 FROM retained`, req.TaskID, *req.ExpectedRun); err != nil {
		t.Fatal(err)
	}
	// Count SQLite page accesses, including cache hits, so warm pages
	// cannot hide a scan. Use one reader connection for all samples.
	f.reader.SetMaxOpenConns(1)
	pagesRead := func() int {
		t.Helper()
		conn, err := f.reader.Conn(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var pages int
		if err := conn.Raw(func(raw any) error {
			status := raw.(driver.DBStatus)
			for _, op := range []driver.DBStatusOp{driver.DBStatusCacheHit, driver.DBStatusCacheMiss} {
				count, _, err := status.Status(op, false)
				if err != nil {
					return err
				}
				pages += count
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return pages
	}
	if _, _, pending, err := f.ReadStopRecoveryTarget(f.ctx, req.TaskID); err != nil || !pending {
		t.Fatalf("open verification dispatch: pending = %t, err = %v", pending, err)
	}
	for range 3 {
		before := pagesRead()
		if _, _, pending, err := f.ReadStopRecoveryTarget(f.ctx, req.TaskID); err != nil || !pending {
			t.Fatalf("unchanged verification dispatch: pending = %t, err = %v", pending, err)
		}
		if accesses := pagesRead() - before; accesses > 128 {
			t.Fatalf("unchanged verification dispatch accessed %d SQLite pages", accesses)
		}
	}
	before := readStopLedger(t, f)
	if err := f.SettleVerificationExit(f.ctx, ports.VerificationExit{
		Run: f.run.Binding, Dispatch: *checks.Dispatch, Executor: executor, Reason: ports.ErrStopped,
	}); err != nil {
		t.Fatal(err)
	}
	if got := readStopLedger(t, f); got != before || got.reason != ports.ErrExecutionUnknown {
		t.Fatalf("verification exit changed the task before STOP settled: %+v -> %+v", before, got)
	}
	if _, _, pending, err := f.ReadStopRecoveryTarget(f.ctx, req.TaskID); err != nil || pending {
		t.Fatalf("resolved verification dispatch: pending = %t, err = %v", pending, err)
	}
	if idle, err := f.RuntimeIdle(f.ctx, req.TaskID, req.ExpectedRun); err != nil || !idle {
		t.Fatalf("runtime after verification exit: idle = %t, err = %v", idle, err)
	}
	if err := f.SettleStop(f.ctx, req, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	if got := readStopLedger(t, f); got.state != "stopped" || got.reason != ports.ErrStopped || got.revision != before.revision+1 || got.stopEvents != before.stopEvents+1 {
		t.Fatalf("STOP after verification exit: %+v, before = %+v", got, before)
	}
}

func TestSettleStopWithChildRecordsChangedObservations(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	child := ports.ProcessIdentity{PID: 9217, Birth: "stop-child"}
	if err := f.RecordRunChild(f.ctx, f.run.Binding, child, nil); err != nil {
		t.Fatal(err)
	}
	req := requestFixtureStop(t, f)
	observe := func(process, disposition ports.ProcessDisposition) stopLedger {
		t.Helper()
		if err := f.SettleStopWithChild(f.ctx, req, process, &child, disposition); err != nil {
			t.Fatal(err)
		}
		return readStopLedger(t, f)
	}
	live := observe(ports.ProcessUnknown, ports.ProcessLive)
	if live.state != "blocked" || live.reason != ports.ErrCleanupBlocked || live.stopEvents != 1 || live.childEvents != 1 {
		t.Fatalf("initial child observation: %+v", live)
	}
	if got := observe(ports.ProcessUnknown, ports.ProcessLive); got != live {
		t.Fatalf("repeated live observation changed the ledger: %+v", got)
	}
	changed := live
	changed.childEvents++
	if got := observe(ports.ProcessUnknown, ports.ProcessUnknown); got != changed {
		t.Fatalf("expected only a new cleanup observation, got %+v", got)
	}
	stopped := observe(ports.ProcessExited, ports.ProcessExited)
	if stopped.state != "stopped" || stopped.reason != ports.ErrStopped || stopped.revision != live.revision+1 || stopped.stopEvents != 2 || stopped.childEvents != 3 {
		t.Fatalf("child exit settlement: %+v", stopped)
	}
	if got := observe(ports.ProcessExited, ports.ProcessExited); got != stopped {
		t.Fatalf("repeated child exit changed the ledger: %+v", got)
	}
}

func TestSettleStopWithChildClearsSettledHostCheckOnce(t *testing.T) {
	f, req, child := stoppedHostCheckFixture(t)
	if err := f.SettleStop(f.ctx, req, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	before := readStopLedger(t, f)
	for range 3 {
		if err := f.SettleStopWithChild(f.ctx, req, ports.ProcessExited, &child, ports.ProcessExited); err != nil {
			t.Fatal(err)
		}
	}
	after := readStopLedger(t, f)
	run, err := f.Run(f.ctx, *req.ExpectedRun)
	if err != nil || run.Child != nil || run.State != ports.RunSettled || after.state != before.state || after.reason != before.reason ||
		after.revision != before.revision+1 || after.stopEvents != before.stopEvents+1 {
		t.Fatalf("host-check cleanup: run = %+v (%v), ledger = %+v, before = %+v", run, err, after, before)
	}
}

// With a warm probe, SQLite only needs the indexed event high water mark.
// Make event-kind reads and visits to older rows fail on the reader connection
// to catch a history scan on unchanged scheduler ticks.
func TestStopRecoveryWaitReadsOnlyEventTipAfterFirstProbe(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	f.openChecks(t)
	req := requestFixtureStop(t, f)
	if err := f.SettleStop(f.ctx, req, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	_, err := f.writer.ExecContext(f.ctx, `WITH RECURSIVE n(i) AS
        (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<8000)
        INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
        SELECT ?,?,'stop_observed','{"state":"blocked"}',0 FROM n`, req.TaskID, r2Run)
	if err != nil {
		t.Fatal(err)
	}
	f.reader.SetMaxOpenConns(1)
	var tip ports.EventID
	if err := f.reader.QueryRowContext(f.ctx, "SELECT max(id) FROM events").Scan(&tip); err != nil {
		t.Fatal(err)
	}
	probe := func() {
		t.Helper()
		_, _, pending, err := f.ReadStopRecoveryTarget(f.ctx, req.TaskID)
		if err != nil || !pending {
			t.Fatalf("waiting = %v, err = %v", pending, err)
		}
	}
	probe()
	view := fmt.Sprintf(`CREATE TEMP VIEW events AS SELECT id,task_id,run_id,detail_json,created_at,
        json_extract('not JSON', '$') AS kind FROM main.events
        WHERE CASE WHEN id >= %d THEN 1 ELSE json_extract('not JSON', '$') END`, tip)
	if _, err := f.reader.ExecContext(f.ctx, view); err != nil {
		t.Fatal(err)
	}
	probe()
	if _, err := f.writer.ExecContext(f.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
        VALUES (?,?,'verification_dispatch_resolved','{}',0)`, req.TaskID, r2Run); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reader.ExecContext(f.ctx, "DROP VIEW temp.events"); err != nil {
		t.Fatal(err)
	}
	if _, _, pending, err := f.ReadStopRecoveryTarget(f.ctx, req.TaskID); err != nil || pending {
		t.Fatalf("new resolution must invalidate the cached wait: pending=%v err=%v", pending, err)
	}
}
