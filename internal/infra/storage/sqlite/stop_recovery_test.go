package sqlite

import (
	"database/sql"
	"os"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const stopFixtureSession = "00000000-0000-0000-0000-000000000001"

func TestUnissuedLaunchQueuesConfirmedStopOnce(t *testing.T) {
	for _, state := range []ports.EffectState{ports.EffectNotIssued, ports.EffectUnknown} {
		t.Run(string(state), func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			setStopFixtureOrigin(t, f)
			intent := ports.LaunchIntent{Run: f.run.Binding, Spec: f.task.Spec.Digest,
				Token: contract.SHA256([]byte("fixture-launch")), Launcher: ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}}
			must(t, f.ReserveRunLaunch(f.ctx, intent))
			stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
			if _, err := f.RequestStop(f.ctx, stop); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if receipt, err := f.SettleRunLaunch(f.ctx, ports.LaunchSettlement{Intent: intent, State: state}); err != nil || receipt.State != state {
					t.Fatalf("launch settlement = %+v, %v", receipt, err)
				}
			}
			if state == ports.EffectNotIssued {
				assertStopFixtureState(t, f, "stopped", ports.ErrLaunchFailed, 1)
			} else {
				assertStopFixtureState(t, f, "blocked", ports.ErrExecutionUnknown, 0)
			}
		})
	}
}

func TestStopRecoveryKeepsIndependentBlockers(t *testing.T) {
	for _, name := range []string{"no remaining blocker", "ACP bridge still open"} {
		t.Run(name, func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			setStopFixtureOrigin(t, f)
			f.claim(t, r2Run)
			remaining := name == "ACP bridge still open"
			must(t, f.write(f.ctx, func(tx *sql.Tx) error {
				if _, err := f.event(f.ctx, tx, fixtureTask, &f.run.Binding.RunID, "worker_dispatch_open", map[string]int{"attempt": 1}); err != nil {
					return err
				}
				if remaining {
					_, err := tx.Exec(`INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json) VALUES('review',?,?,1,'{}')`, fixtureTask, r2Run)
					return err
				}
				return nil
			}))
			stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
			if _, err := f.RequestStop(f.ctx, stop); err != nil {
				t.Fatal(err)
			}
			must(t, f.SettleStop(f.ctx, stop, ports.ProcessExited))
			doc, err := f.RecoveryEvidence(f.ctx, fixtureTask, r2Run)
			must(t, err)
			view, err := record.Decode[recoveryView](string(doc))
			if err != nil || view.Token == "" {
				t.Fatalf("recovery evidence = %+v, %v", view, err)
			}
			recovery := ports.RecoveryResolution{Run: f.run.Binding, Actor: "fixture", Token: view.Token, Evidence: contract.SHA256([]byte("fixture evidence"))}
			for range 2 {
				if got, err := f.RecordRecovery(f.ctx, recovery); err != nil || got.State != ports.EffectApplied {
					t.Fatalf("recovery = %+v, %v", got, err)
				}
			}
			if remaining {
				assertStopFixtureState(t, f, "blocked", ports.ErrCleanupBlocked, 0)
			} else {
				assertStopFixtureState(t, f, "stopped", ports.ErrStopped, 1)
			}
			if doc, err := f.RecoveryEvidence(f.ctx, fixtureTask, r2Run); err != nil || doc != nil {
				t.Fatalf("reconciled dispatch still pending: %s, %v", doc, err)
			}
		})
	}
}

func TestStoppedTaskWithHistoricalUnknownHasNoActionItem(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	must(t, f.write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET status='stopped', reason='EXECUTION_UNKNOWN', stop_requested=1 WHERE id=?`, fixtureTask)
		return err
	}))
	items, err := f.ActionItemTasks(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Task.ID == fixtureTask {
			t.Fatalf("stopped task retained an actionable item: %+v", item)
		}
	}
}

func setStopFixtureOrigin(t *testing.T, f r2Fixture) {
	t.Helper()
	must(t, f.write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?`, stopFixtureSession, fixtureTask)
		return err
	}))
}

func assertStopFixtureState(t *testing.T, f r2Fixture, state ports.TaskState, reason ports.ErrorCode, count int) {
	t.Helper()
	row, err := f.Task(f.ctx, fixtureTask)
	if err != nil || row.Summary.State != state || row.Summary.Blocker == nil || *row.Summary.Blocker != reason {
		t.Fatalf("task state = %+v, %v, want %s (%s)", row.Summary, err, state, reason)
	}
	notices, err := f.NoticeHistory(f.ctx, fixtureTask)
	if err != nil || len(notices) != count {
		t.Fatalf("notice history = %+v, %v, want %d", notices, err, count)
	}
	if count > 0 {
		n := notices[0]
		if n.Kind != ports.NoticeStopped || n.Target == nil || *n.Target != stopFixtureSession || n.DedupeKey != "stopped:"+string(fixtureTask)+":"+string(r2Run) {
			t.Fatalf("stop notice = %+v", n)
		}
	}
}
