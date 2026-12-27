package integrationtests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
)

func TestC05LaunchIntentCrashWindows(t *testing.T) {
	for _, stage := range []string{"before-spawn", "after-spawn-before-registration", "after-worker-before-settle"} {
		t.Run(stage, func(t *testing.T) {
			f := newLocal(t)
			row := f.seed(t, taskOne, runOne, f.repo)
			prep := ports.RunPreparation{Task: row.Summary.Task, RunID: runOne, Kind: ports.RunInitial, Frozen: row.Spec}
			launcher := runtime.Launcher{Rows: f.store, Runs: f.store, Inspector: f.process, Locks: platform.Locks{}, RuntimeRoot: filepath.Join(f.root, "runtime")}
			var want ports.EffectState
			switch stage {
			case "before-spawn":
				// No absolute executable or environment, so the reserved launch fails before spawn.
				got, err := launcher.Launch(f.ctx, prep)
				if got.State != ports.EffectNotIssued || err == nil {
					t.Fatalf("launch: %+v %v", got, err)
				}
				want = ports.EffectNotIssued
			default:
				run, err := f.store.Run(f.ctx, runOne)
				must(t, err)
				ident, err := f.process.Identify(f.ctx, os.Getpid())
				must(t, err)
				token := contract.SHA256([]byte("fixture-token"))
				must(t, f.store.ReserveRunLaunch(f.ctx, ports.LaunchIntent{Run: run.Binding, Spec: row.Spec.Digest, Token: token, Launcher: ident}))
				f.process.disposition = ports.ProcessAbsent
				want = ports.EffectUnknown
				if stage == "after-worker-before-settle" {
					claim := ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: ident, LaunchToken: token}
					must(t, f.store.MarkRunStarted(f.ctx, claim))
					claimed, err := f.store.ClaimRun(f.ctx, claim)
					must(t, err)
					must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: claimed.Binding, Event: &ports.Event{
						Kind: "worker_finished", Detail: json.RawMessage(`{"attempt":1,"status":"completed"}`),
					}}))
					_, err = f.store.ClaimRun(f.ctx, claim)
					requireCode(t, err, ports.ErrBusy)
					_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: claimed.Binding, ExpectedRevision: row.Revision, State: "blocked"})
					requireCode(t, err, ports.ErrBusy)
					want = ports.EffectApplied
				}
			}
			for range 2 {
				got, err := launcher.ReconcileLaunch(f.ctx, prep)
				must(t, err)
				if got.State != want {
					t.Fatalf("reconcile: %+v, want %s", got, want)
				}
			}
			runs, err := f.store.Runs(f.ctx, taskOne)
			must(t, err)
			if len(runs) != 1 || runs[0].Binding.RunID != runOne || runs[0].Launch == nil {
				t.Fatalf("lost launch identity: %+v", runs)
			}
			single, err := f.store.Run(f.ctx, runOne)
			must(t, err)
			if !reflect.DeepEqual(runs[0].Launch, single.Launch) || !reflect.DeepEqual(runs[0].Preparation, single.Preparation) {
				t.Fatal("run list and single run disagree on persisted preparation or launch evidence")
			}
		})
	}
}

type launchFunc struct {
	ports.RunLauncher
	launch func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error)
}

func (f launchFunc) Launch(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
	return f.launch(ctx, p)
}

func TestLocalControlsUseActiveRunWithHistoricalRuns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active ports.RunID
	}{
		{name: "active run", active: runOne},
		{name: "cleared active run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocal(t)
			f.seed(t, taskOne, tc.active, f.repo)
			db := openSQLite(t, f.path)
			defer db.Close()
			_, err := db.ExecContext(f.ctx, `WITH RECURSIVE history(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM history WHERE i<513)
				INSERT INTO runs(id,task_id,kind,phase,created_at,settled_at)
				SELECT printf('run-%032x',i),?,'resume','settled',i,i FROM history`, taskOne)
			must(t, err)
			_, err = db.ExecContext(f.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
				VALUES(?,?,'run_prepared','[]',1)`, taskOne, runTwo)
			must(t, err)
			// A history read encounters malformed preparation evidence. Neither
			// control operation needs to load evidence for any historical run.
			_, err = f.store.Runs(f.ctx, taskOne)
			requireCode(t, err, ports.ErrStateCorrupt)
			var want *ports.RunID
			if tc.active != "" {
				want = &tc.active
			}
			caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
			q, err := f.app.Ask(f.ctx, caller, ports.AskRequest{TaskID: taskOne, Kind: "fixture", Question: "Proceed?"})
			must(t, err)
			if !reflect.DeepEqual(q.RunID, want) {
				t.Fatalf("question run = %v, want %v", q.RunID, want)
			}
			r, err := f.app.Stop(f.ctx, caller, ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}})
			must(t, err)
			row, err := f.store.Task(f.ctx, taskOne)
			must(t, err)
			if !reflect.DeepEqual(r.RunID, want) || r.State != ports.EffectApplied || !row.Stop || row.Summary.State != "stopped" {
				t.Fatalf("STOP receipt = %+v, task = %+v", r, row.Summary)
			}
			old, err := f.store.Run(f.ctx, "run-00000000000000000000000000000003")
			must(t, err)
			if old.State != ports.RunSettled || old.Reason != nil || f.process.groupCalls != 0 {
				t.Fatalf("STOP changed historical run or signaled a process: %+v, groups = %d", old, f.process.groupCalls)
			}
		})
	}
}
