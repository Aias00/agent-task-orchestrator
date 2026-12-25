package integrationtests

import (
	"context"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestQuotaRecoveryScheduler(t *testing.T) {
	for _, scenario := range []string{"restart_and_compete", "no_grant", "revoke", "revoke_after_prepare", "input_after_prepare", "stop", "new_run", "unknown_launch", "unknown_execution", "missing_reset"} {
		t.Run(scenario, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, func(w map[string]any) {
				w["quota_recovery"] = true
				w["agent"] = map[string]any{"kind": "codex", "transport": "app_server", "model": "synthetic-model"}
			})
			*fixtureExecutorFields(r.engine).Live = r.store
			r.app.Worktrees = r.engine.Worktrees
			reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
			binding := contract.SHA256([]byte("synthetic quota account binding"))
			const known = `{"failure":{"source":"account_rate_limits","code":"PROVIDER_QUOTA_EXHAUSTED","category":"quota","phase":"pre_execution","execution":"none","side_effects":"none","origin":"external"}}`
			const unknown = `{"failure":{"source":"account_rate_limits","code":"PROVIDER_QUOTA_EXHAUSTED","category":"quota","phase":"submitted","execution":"unknown","side_effects":"unknown","origin":"external"}}`
			var resumed atomic.Int32
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if !req.QuotaProbe {
					t.Error("frozen quota probe was lost")
				}
				if req.Dispatch.Run.RunID != runOne {
					resumed.Add(1)
					if req.QuotaBinding != binding {
						t.Error("recovered dispatch lost original provider binding")
					}
					return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
				}
				result := ports.WorkerResult{Status: ports.WorkerBlocked, FailureCode: pointer(ports.ErrProviderQuota),
					Quota: &ports.ProviderQuota{ResetAt: reset, Binding: binding}, Metadata: []byte(known)}
				if scenario == "unknown_execution" {
					result.Metadata = []byte(unknown)
				}
				if scenario == "missing_reset" {
					result.Quota = nil
				}
				return result
			}
			wantBlock := ports.ErrProviderQuota
			if scenario == "unknown_execution" {
				wantBlock = ports.ErrExecutionUnknown
			}
			r.run(t, "blocked", wantBlock)
			svc := &host.Services{Local: r.store, App: r.app}
			read := func() ports.QuotaStatus {
				t.Helper()
				reply := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
				requireReply(t, reply, "")
				if strings.Contains(string(reply.Data), string(binding)) {
					t.Fatal("normal status exposed private provider binding")
				}
				return decode[struct{ Quota ports.QuotaStatus }](t, reply.Data).Quota
			}
			status := read()
			if status.Provider != ports.ProviderCodex || status.Run != runOne || status.Evidence == 0 ||
				(scenario != "missing_reset" && (status.EarliestResume == nil || !status.EarliestResume.Equal(reset))) {
				t.Fatalf("normal status lost quota evidence: %+v", status)
			}
			var launches atomic.Int32
			// Synthetic provider dispatch, with the same durable launch reservation
			// as the native launcher and no external process or account.
			launcher := launchFunc{RunLauncher: &runtime.Launcher{Rows: r.store, Runs: r.store, Inspector: r.process}, launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
				run, err := svc.Local.Run(ctx, p.RunID)
				if err != nil {
					return ports.LaunchReceipt{}, err
				}
				if run.Launch != nil || run.State != ports.RunLaunching {
					return ports.LaunchReceipt{}, nil
				}
				self, err := r.process.Identify(ctx, os.Getpid())
				if err != nil {
					return ports.LaunchReceipt{}, err
				}
				p.LaunchToken = contract.SHA256([]byte("synthetic launch token"))
				intent := ports.LaunchIntent{Run: run.Binding, Spec: p.Frozen.Digest, Token: p.LaunchToken, Launcher: self}
				if err = svc.Local.ReserveRunLaunch(ctx, intent); err != nil {
					return ports.LaunchReceipt{}, err
				}
				launches.Add(1)
				if scenario == "unknown_launch" {
					// Leave a durable reservation and no receipt. The subsequent
					// scheduler must reconcile it, with no second launch.
					return ports.LaunchReceipt{State: ports.EffectUnknown}, nil
				}
				if err := svc.Local.MarkRunStarted(ctx, ports.RunClaim{TaskID: taskOne, RunID: p.RunID, Identity: self, LaunchToken: p.LaunchToken}); err != nil {
					return ports.LaunchReceipt{}, err
				}
				return ports.LaunchReceipt{State: ports.EffectApplied}, r.engine.Execute(ctx, p)
			}}
			r.app.Launcher = launcher
			if scenario == "unknown_execution" || scenario == "missing_reset" {
				_, err := svc.SetQuotaGrant(r.ctx, taskOne, runOne, true)
				if err == nil || status.Authorization != "ineligible" || (scenario == "missing_reset" && status.EarliestResume != nil) {
					t.Fatalf("ineligible failure accepted: %+v, %v", status, err)
				}
			} else if scenario != "no_grant" {
				granted, err := svc.SetQuotaGrant(r.ctx, taskOne, runOne, true)
				must(t, err)
				if granted.Authorization != "granted" || granted.Recovery != "waiting" {
					t.Fatalf("grant unavailable before reset: %+v", granted)
				}
			}
			must(t, svc.TickQuotaRecovery(r.ctx, taskOne, reset.Add(-time.Nanosecond)))
			runs, err := r.store.Runs(r.ctx, taskOne)
			must(t, err)
			if len(runs) != 1 || launches.Load() != 0 {
				t.Fatalf("premature recovery: runs=%d launches=%d", len(runs), launches.Load())
			}
			switch scenario {
			case "revoke":
				revoked, err := svc.SetQuotaGrant(r.ctx, taskOne, runOne, false)
				must(t, err)
				if revoked.Authorization != "revoked" {
					t.Fatalf("revocation lost: %+v", revoked)
				}
			case "stop":
				_, err := r.app.Stop(r.ctx, auth.LocalCaller(), ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}})
				must(t, err)
			case "new_run":
				row, err := r.store.Task(r.ctx, taskOne)
				must(t, err)
				_, err = r.store.PrepareRun(r.ctx, ports.RunPreparation{Task: row.Summary.Task, Kind: ports.RunResume, RunID: runTwo,
					Frozen: row.Spec, Worktree: row.Worktree, ExpectedRowRevision: row.Revision})
				must(t, err)
			}
			tick := func() error { return svc.TickQuotaRecovery(r.ctx, taskOne, reset) }
			compete := func() {
				var wg sync.WaitGroup
				for range 2 {
					wg.Go(func() {
						if err := tick(); err != nil {
							switch contract.PublicError(err).Code {
							case ports.ErrStaleRequest, ports.ErrBusy, ports.ErrRequestConflict:
							default:
								t.Errorf("scheduler competition: %v", err)
							}
						}
					})
				}
				wg.Wait()
			}
			if scenario == "restart_and_compete" {
				compete()
			} else {
				must(t, tick())
			}
			if scenario == "revoke_after_prepare" {
				revoked, err := svc.SetQuotaGrant(r.ctx, taskOne, runOne, false)
				must(t, err)
				if revoked.Recovery != "revoked" {
					t.Fatalf("prepared run was not revoked: %+v", revoked)
				}
			}
			if scenario == "input_after_prepare" {
				_, err := r.app.InputAdd(r.ctx, auth.LocalCaller(), ports.InputAddRequest{
					Mutation: ports.Mutation{Key: pointer(ports.RequestKey("quota-fresh-input")), Target: ports.TaskTarget{TaskID: taskOne}},
					Text:     "new material invalidates the quota authorization binding"})
				must(t, err)
			}
			reopened, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "synthetic", false, r.process)
			must(t, err)
			defer func() { must(t, reopened.Close()) }()
			svc.Local = reopened
			if scenario == "restart_and_compete" {
				compete()
			} else {
				must(t, tick())
			}
			must(t, tick())
			runs, err = reopened.Runs(r.ctx, taskOne)
			must(t, err)
			want := [3]int{1, 0, 0}
			switch scenario {
			case "restart_and_compete":
				want = [3]int{2, 1, 1}
				if got := read(); got.Recovery != "resumed" || got.ResumedRun == nil {
					t.Fatalf("successful recovery missing from status: %+v", got)
				}
			case "unknown_launch":
				want = [3]int{2, 1, 0}
				got := read()
				if got.Recovery != "reconciling" || got.ResumedRun == nil {
					t.Fatalf("unknown launch was not retained: %+v", got)
				}
				// Reconcile the existing reservation once the launcher is
				// witnessed absent. This is the production launcher path.
				r.process.disposition = ports.ProcessAbsent
				r.app.Launcher = &runtime.Launcher{Rows: reopened, Runs: reopened, Inspector: r.process}
				must(t, tick())
				if got := read(); got.Recovery != "execution_unknown" {
					t.Fatalf("unknown launch was not reconciled: %+v", got)
				}
				must(t, tick())
			case "new_run", "revoke_after_prepare", "input_after_prepare":
				want = [3]int{2, 0, 0}
			}
			if got := [3]int{len(runs), int(launches.Load()), int(resumed.Load())}; !reflect.DeepEqual(got, want) {
				t.Fatalf("runs, launches, resumed dispatches = %v, want %v", got, want)
			}
		})
	}
}
