package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

type observationRows struct {
	ports.TaskRows
	run func(context.Context) (ports.RunRecord, error)
}

func (s observationRows) Run(ctx context.Context, _ ports.RunID) (ports.RunRecord, error) {
	return s.run(ctx)
}

type observationLedger struct {
	ports.LocalRunTx
	child    *ports.ProcessIdentity
	starts   int
	progress ports.RunProgress
	stopErr  error
	requests int
	stopped  bool
	rejected int
	settled  ports.ProcessDisposition
}

func (l *observationLedger) RecordChild(_ context.Context, _ ports.RunBinding, child *ports.ProcessIdentity) error {
	l.child = child
	if child != nil {
		l.starts++
	}
	return nil
}

func (l *observationLedger) SaveProgress(_ context.Context, p ports.RunProgress) error {
	// Match owned(..., false) in the local store. Cleanup can still clear
	// the recorded child after STOP, but progress is fenced.
	if l.stopped {
		l.rejected++
		return invalid(ports.ErrStopped)
	}
	l.progress = p
	return nil
}

func (l *observationLedger) RequestStop(_ context.Context, req ports.StopRequest) (ports.ControlReceipt, error) {
	l.requests++
	if req.ExpectedRun == nil || !req.RequireExpectedRun {
		return ports.ControlReceipt{}, invalid(ports.ErrBindingChanged)
	}
	if l.stopErr == nil {
		l.stopped = true
	}
	return ports.ControlReceipt{}, l.stopErr
}

func (l *observationLedger) SettleStop(_ context.Context, req ports.StopRequest, disposition ports.ProcessDisposition) error {
	if !l.stopped || req.ExpectedRun == nil || l.child != nil {
		return invalid(ports.ErrBindingChanged)
	}
	l.settled = disposition
	return nil
}

func TestRunningStopObservationFence(t *testing.T) {
	for _, fault := range []string{"run", "parent", "parent_stop", "lost_owner", "lost_child", "shutdown", "shutdown_write"} {
		t.Run(fault, func(t *testing.T) {
			binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner", Attempt: 1}
			parent := ports.TaskID("parent")
			shutdown, signal := context.WithCancel(t.Context())
			defer signal()
			tx := &observationLedger{}
			var reads, parents int
			var first time.Time
			rows := observationRows{run: func(ctx context.Context) (ports.RunRecord, error) {
				row := ports.RunRecord{State: ports.RunRunning, Binding: binding, Child: tx.child}
				if tx.child == nil {
					return row, nil
				}
				reads++
				if reads == 1 {
					first = time.Now()
					if fault == "shutdown" || fault == "shutdown_write" {
						signal()
						if fault == "shutdown_write" {
							tx.stopErr = context.DeadlineExceeded
						}
					} else if fault != "parent" && fault != "parent_stop" {
						return ports.RunRecord{}, fmt.Errorf("private ledger detail: %w", context.DeadlineExceeded)
					}
				}
				if reads == 2 {
					end, ok := ctx.Deadline()
					if !ok || end.After(first.Add(cleanupWindow)) {
						t.Fatal("unbounded confirmation call")
					}
					switch fault {
					case "lost_owner":
						row.Binding.Owner = "successor"
					case "lost_child":
						row.Child = nil
					}
				}
				return row, nil
			}}
			engine := &Executor{Rows: rows, Runs: tx, Inspector: platform.Inspector{}, ParentStopped: func(context.Context, ports.TaskID) (bool, error) {
				if tx.child != nil {
					parents++
					if parents == 1 && (fault == "parent" || fault == "parent_stop") {
						return false, fmt.Errorf("private parent detail: %w", context.DeadlineExceeded)
					}
					return fault == "parent_stop", nil
				}
				return false, nil
			}}
			r := execution{engine: engine, binding: binding, shutdown: shutdown}
			r.prep.Task.ParentID = &parent
			hooks := r.hooks(t.Context()).Exec
			group := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 1234, Birth: "fixture"}, PGID: 1234}
			if err := hooks.Started(group); err != nil {
				t.Fatal(err)
			}
			hooks.Dispatched(group.Leader)
			stop, err := platform.PollStop(t.Context(), hooks)
			if tx.starts != 1 {
				t.Fatal("child registered again during recheck")
			}
			switch fault {
			case "lost_owner", "lost_child":
				if stop || codeOf(err, "") != ports.ErrBindingChanged || reads != 2 || parents != 0 {
					t.Fatalf("bad fence: stop=%v err=%v reads=%d parents=%d", stop, err, reads, parents)
				}
			case "shutdown", "shutdown_write":
				if stop != (tx.stopErr == nil) || !errors.Is(err, tx.stopErr) || tx.requests != 1 || reads != 1 {
					t.Fatalf("shutdown stop=%v err=%v reads=%d writes=%d", stop, err, reads, tx.requests)
				}
			default:
				if stop != (fault == "parent_stop") || err != nil || reads != 2 || parents == 0 {
					t.Fatalf("recheck stop=%v err=%v reads=%d parents=%d", stop, err, reads, parents)
				}
			}
		})
	}
}

func TestStopObservationUnknownAndCleanupEvidence(t *testing.T) {
	binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner", Attempt: 1}
	tx := &observationLedger{}
	started := false
	rows := observationRows{run: func(ctx context.Context) (ports.RunRecord, error) {
		if started {
			return ports.RunRecord{}, fmt.Errorf("private query argument: %w", context.DeadlineExceeded)
		}
		return ports.RunRecord{State: ports.RunRunning, Binding: binding, Child: tx.child}, nil
	}}
	r := execution{engine: &Executor{Rows: rows, Runs: tx, Inspector: platform.Inspector{}}, binding: binding, path: t.TempDir()}
	hooks := r.hooks(t.Context()).Exec
	dispatched := hooks.Dispatched
	hooks.Dispatched = func(id ports.ProcessIdentity) {
		dispatched(id)
		started = true
	}
	result, err := (platform.Executor{}).Run(t.Context(), ports.ExecRequest{Argv: []string{"/bin/sleep", "10"},
		Directory: t.TempDir(), Env: []string{}, NewSession: true}, hooks)
	if !errors.Is(err, platform.ErrStopObservation) || result.Cleanup != ports.ProcessExited || result.ExitCode == nil || tx.starts != 1 {
		t.Fatalf("process = %+v, starts=%d err=%v", result, tx.starts, err)
	}
	if err := r.cleanup(t.Context()); err != nil || tx.child != nil {
		t.Fatalf("recorded child cleanup = %v, child=%v", err, tx.child)
	}
	ev := tx.progress.Event
	if ev == nil || ev.Kind != "stop_observation" || !bytes.Contains(ev.Detail, []byte("run_state")) ||
		!bytes.Contains(ev.Detail, []byte("short_query_deadline")) || bytes.Contains(ev.Detail, []byte("private")) {
		t.Fatalf("missing or unredacted control evidence: %+v", ev)
	}
	decision := classifyWorker(ports.WorkerResult{ExitCode: result.ExitCode}, err, r.launched)
	if decision.effect != ports.EffectUnknown || decision.reason != ports.ErrExecutionUnknown || decision.retry {
		t.Fatalf("unreported worker classified as %+v", decision)
	}
}

func TestControlReadsShareExistingWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.WithoutCancel(t.Context())
		binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner"}
		tx := &observationLedger{}
		checks := 0
		active := false
		rows := observationRows{run: func(query context.Context) (ports.RunRecord, error) {
			if active {
				checks++
				<-query.Done()
				return ports.RunRecord{}, query.Err()
			}
			return ports.RunRecord{State: ports.RunRunning, Binding: binding, Child: tx.child}, nil
		}}
		r := execution{engine: &Executor{Rows: rows, Runs: tx}, binding: binding}
		hooks := r.hooks(ctx).Exec
		group := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 1234, Birth: "fixture"}, PGID: 1234}
		if err := hooks.Started(group); err != nil {
			t.Fatal(err)
		}
		hooks.Dispatched(group.Leader)
		active = true
		start := time.Now()
		stopped, err := platform.PollStop(ctx, hooks)
		if stopped || !errors.Is(err, platform.ErrStopObservation) || checks != 2 ||
			time.Since(start) != cleanupWindow || ctx.Err() != nil {
			t.Fatalf("control fence stop=%v err=%v reads=%d elapsed=%v", stopped, err, checks, time.Since(start))
		}
		o := r.stopObservation
		if o == nil || o.failures != 2 || o.source != "run_state" || o.cause != "confirmation_deadline" || o.recovered {
			t.Fatalf("second failed read missing: %+v", o)
		}
	})
}

func TestConfirmationDeadlineSourceAndOuterCancellation(t *testing.T) {
	for _, mode := range []string{"parent_deadline", "parent_late_result", "outer_deadline", "outer_cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parentCtx := context.WithoutCancel(t.Context())
				var ctx context.Context
				var cancel context.CancelFunc
				if mode == "outer_deadline" {
					ctx, cancel = context.WithTimeout(parentCtx, 6*time.Second)
				} else {
					ctx, cancel = context.WithCancel(parentCtx)
				}
				defer cancel()
				tx := &observationLedger{}
				binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner"}
				var reads, parents int
				rows := observationRows{run: func(query context.Context) (ports.RunRecord, error) {
					reads++
					if reads == 1 {
						<-query.Done()
						return ports.RunRecord{}, query.Err()
					}
					return ports.RunRecord{State: ports.RunRunning, Binding: binding, Child: tx.child}, nil
				}}
				r := execution{engine: &Executor{Rows: rows, Runs: tx}, binding: binding}
				parent := ports.TaskID("parent")
				r.prep.Task.ParentID = &parent
				r.engine.ParentStopped = func(call context.Context, _ ports.TaskID) (bool, error) {
					parents++
					if mode == "outer_cancel" {
						cancel()
					}
					<-call.Done()
					if mode == "parent_late_result" {
						return false, nil
					}
					return false, fmt.Errorf("private argument: %w", call.Err())
				}
				hooks := r.hooks(ctx).Exec
				g := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 1234, Birth: "fixture"}, PGID: 1234}
				if err := hooks.Started(g); err != nil {
					t.Fatal(err)
				}
				hooks.Dispatched(g.Leader)
				start := time.Now()
				stop, err := platform.PollStop(ctx, hooks)
				o := r.stopObservation
				if stop || err == nil || reads != 2 || parents != 1 || o == nil || o.recovered || o.firstSource != "run_state" ||
					o.firstCause != "short_query_deadline" || bytes.Contains([]byte(err.Error()), []byte("private")) {
					t.Fatalf("stop=%v err=%v reads=%d parents=%d observation=%+v", stop, err, reads, parents, o)
				}
				if mode == "parent_deadline" || mode == "parent_late_result" {
					if !errors.Is(err, platform.ErrStopObservation) || ctx.Err() != nil || time.Since(start) != cleanupWindow ||
						o.failures != 2 || o.source != "parent_stop" || o.cause != "confirmation_deadline" {
						t.Fatalf("control fence err=%v elapsed=%v observation=%+v", err, time.Since(start), o)
					}
				} else if ctx.Err() == nil || !errors.Is(err, ctx.Err()) || errors.Is(err, platform.ErrStopObservation) || o.failures != 1 {
					t.Fatalf("caller cancellation err=%v ctx=%v observation=%+v", err, ctx.Err(), o)
				}
			})
		})
	}
}

func TestStopConfirmationAfterReap(t *testing.T) {
	for _, mode := range []string{"dag_parent", "standalone_busy", "local_stop", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			tx := &observationLedger{}
			binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner", Attempt: 1}
			if mode == "dag_parent" {
				parent, generation := ports.TaskID("parent"), ports.Generation(1)
				binding.Task.ParentID, binding.Task.Generation = &parent, &generation
			}
			shutdown, signal := context.WithCancel(ctx)
			defer signal()
			var active bool
			var reads, parents int
			engine := &Executor{Runs: tx, Inspector: platform.Inspector{}}
			engine.Rows = observationRows{run: func(context.Context) (ports.RunRecord, error) {
				if active {
					reads++
					switch {
					case mode == "standalone_busy" && reads <= 2:
						return ports.RunRecord{}, &ports.APIError{Code: ports.ErrBusy, Message: "private argument"}
					case reads == 1:
						return ports.RunRecord{}, fmt.Errorf("private query: %w", context.DeadlineExceeded)
					case mode == "local_stop":
						tx.stopped = true
					case mode == "shutdown":
						signal()
					}
				}
				return ports.RunRecord{State: ports.RunRunning, Binding: binding, Stop: tx.stopped, Child: tx.child}, nil
			}}
			engine.ParentStopped = func(context.Context, ports.TaskID) (bool, error) {
				parents++
				return active, nil
			}
			r := execution{engine: engine, binding: binding, path: t.TempDir(), shutdown: shutdown}
			r.prep.Task = binding.Task
			hooks := r.hooks(ctx).Exec
			dispatch := hooks.Dispatched
			hooks.Dispatched = func(id ports.ProcessIdentity) { dispatch(id); active = true }
			result, err := (platform.Executor{}).Run(ctx, ports.ExecRequest{
				Argv: []string{"/bin/sleep", "10"}, Directory: t.TempDir(), Env: []string{}, NewSession: true,
			}, hooks)
			if tx.starts != 1 || reads != 2 || result.Cleanup != ports.ProcessExited || result.ExitCode == nil || *result.ExitCode >= 0 {
				t.Fatalf("result=%+v err=%v launches=%d reads=%d", result, err, tx.starts, reads)
			}
			busy := mode == "standalone_busy"
			if busy != errors.Is(err, platform.ErrStopObservation) || !busy && (err != nil || result.Code != ports.ErrStopped) {
				t.Fatalf("control outcome=%+v err=%v", result, err)
			}
			// Verification.invoke and runACP both check STOP again after
			// cleanup. A standalone run does not install a Reaped callback.
			stop, finalErr := hooks.Stop(ctx)
			if finalErr != nil || stop == busy || reads != 3 || r.stopObservation == nil || r.stopObservation.recovered {
				t.Fatalf("after reap: stop=%v err=%v reads=%d evidence=%+v", stop, finalErr, reads, r.stopObservation)
			}
			if binding.Task.ParentID != nil && (!r.descendants.reaped || parents != 4 || tx.stopped) {
				t.Fatalf("parent stop lost: reaped=%v parent reads=%d local stop=%v", r.descendants.reaped, parents, tx.stopped)
			}
			if err := r.cleanup(ctx); err != nil || tx.child != nil {
				t.Fatalf("cleanup: %v, child=%v", err, tx.child)
			}
			if mode == "shutdown" && tx.requests != 1 || mode != "shutdown" && tx.requests != 0 {
				t.Fatalf("shutdown requests=%d", tx.requests)
			}
			if tx.stopped {
				if err := r.finishStop(ctx); err != nil || tx.settled != ports.ProcessExited || tx.rejected != 1 || tx.progress.Event != nil {
					t.Fatalf("STOP settlement=%s err=%v rejected progress=%d", tx.settled, err, tx.rejected)
				}
				data, err := os.ReadFile(filepath.Join(r.path, "runner.log"))
				if err != nil || bytes.Contains(data, []byte("private")) || !bytes.HasPrefix(data, []byte("stop_observation ")) {
					t.Fatalf("private cleanup diagnostic missing or unsafe: %q %v", data, err)
				}
				var detail map[string]any
				if json.Unmarshal(bytes.TrimPrefix(data, []byte("stop_observation ")), &detail) != nil ||
					detail["source"] != "run_state" || detail["cause"] != "short_query_deadline" || detail["failures"] != float64(1) ||
					detail["recovered"] != false || detail["child_cleared"] != true || detail["cleanup"] == "unknown" {
					t.Fatalf("incomplete cleanup evidence: %s", data)
				}
			} else if ev := tx.progress.Event; ev == nil || !bytes.Contains(ev.Detail, []byte(`"recovered":false`)) {
				t.Fatalf("post-reap check changed diagnosis: %+v", ev)
			}
		})
	}
}

func TestShutdownDuringParentObservation(t *testing.T) {
	for _, gate := range []bool{true, false} {
		for _, writeFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("gate=%t/write_failure=%t", gate, writeFails), func(t *testing.T) {
				ctx := t.Context()
				shutdown, signal := context.WithCancel(ctx)
				defer signal()
				parent := ports.TaskID("parent")
				binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner"}
				tx := &observationLedger{}
				if writeFails {
					tx.stopErr = context.DeadlineExceeded
				}
				var launched, reads, parents int
				rows := observationRows{run: func(context.Context) (ports.RunRecord, error) {
					if launched != 0 {
						reads++
						if reads == 1 {
							return ports.RunRecord{}, context.DeadlineExceeded
						}
					}
					return ports.RunRecord{State: ports.RunRunning, Binding: binding, Child: tx.child, Stop: tx.stopped}, nil
				}}
				engine := &Executor{Rows: rows, Runs: tx, Inspector: platform.Inspector{}}
				engine.ParentStopped = func(context.Context, ports.TaskID) (bool, error) {
					if tx.child != nil && gate == (launched == 0) {
						parents++
						signal()
					}
					return false, nil
				}
				r := execution{engine: engine, binding: binding, shutdown: shutdown, path: t.TempDir()}
				r.prep.Task.ParentID = &parent
				hooks := r.hooks(ctx).Exec
				dispatch := hooks.Dispatched
				hooks.Dispatched = func(id ports.ProcessIdentity) { dispatch(id); launched++ }
				result, err := (platform.Executor{}).Run(ctx, ports.ExecRequest{Argv: []string{"/bin/sleep", "10"},
					Directory: t.TempDir(), Env: []string{}, NewSession: true}, hooks)
				if tx.starts != 1 || tx.requests != 1 || parents != 1 || gate && launched != 0 || !gate && (launched != 1 || reads != 2) {
					t.Fatalf("starts=%d requests=%d parents=%d dispatches=%d reads=%d err=%v", tx.starts, tx.requests, parents, launched, reads, err)
				}
				if writeFails {
					if !errors.Is(err, context.Canceled) || !errors.Is(err, tx.stopErr) || errors.Is(err, platform.ErrStopObservation) {
						t.Fatalf("shutdown write became a retryable read: %v", err)
					}
				} else if result.Code != ports.ErrStopped || !tx.stopped {
					t.Fatalf("shutdown during parent read failed: %+v err=%v", result, err)
				}
				if !gate && (result.Cleanup != ports.ProcessExited || r.stopObservation == nil || r.stopObservation.recovered) {
					t.Fatalf("confirmation continued: %+v evidence=%+v", result, r.stopObservation)
				}
				if _, err := hooks.Stop(ctx); !errors.Is(err, tx.stopErr) || tx.requests != 1 {
					t.Fatalf("post-check repeated control operation: requests=%d err=%v", tx.requests, err)
				}
				if err := r.cleanup(ctx); err != nil || tx.child != nil {
					t.Fatalf("unsettled child=%v cleanup=%v", tx.child, err)
				}
			})
		}
	}
}
