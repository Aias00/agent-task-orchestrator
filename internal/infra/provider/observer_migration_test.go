package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type observerProtocolChild struct {
	*appChild
	write        func(context.Context, object) error
	stdoutFrames <-chan []byte
}

func (c observerProtocolChild) Write(ctx context.Context, data []byte) error {
	row, err := decode(bytes.TrimSpace(data))
	if err != nil {
		return err
	}
	return c.write(ctx, row)
}

func (c observerProtocolChild) ReadStdout(ctx context.Context, data []byte) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case frame, ok := <-c.stdoutFrames:
		if !ok {
			return 0, io.EOF
		}
		if len(frame) > len(data) {
			return 0, io.ErrShortBuffer
		}
		return copy(data, frame), nil
	}
}

func TestObserverNativeTurnDeadlinePolicy(t *testing.T) {
	const ackAt = 7201 * time.Second
	const terminalAt = 86401 * time.Second
	const stopAt = 7210 * time.Second
	for _, mode := range []string{"late-terminal", "confirmed-stop", "unconfirmed-stop"} {
		t.Run(mode, func(t *testing.T) {
			req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
			work, err := filepath.EvalSymlinks(req.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			exe, home := fixtureExecutable(t), fixtureWorkerCodexHome(t)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var events []ports.ProviderEvent
				var writes []string
				var interrupted time.Time
				req.Hooks.Event = func(_ context.Context, event ports.ProviderEvent) error {
					events = append(events, event)
					return nil
				}
				req.Hooks.Exec.Stop = func(context.Context) (bool, error) {
					return mode != "late-terminal" && time.Since(start) >= stopAt, nil
				}
				frames := make(chan []byte, 8)
				frame := func(row any) { frames <- append(jsonData(row), '\n') }
				terminal := func(thread, status string) {
					frame(map[string]any{"method": "turn/completed", "params": map[string]any{
						"threadId": thread, "turn": map[string]string{"id": "fixture-turn", "status": status}}})
				}
				child := observerProtocolChild{appChild: &appChild{}, stdoutFrames: frames, write: func(ctx context.Context, row object) error {
					method := field[string](row, "method")
					writes = append(writes, method)
					reply := func(result any) { frame(map[string]any{"id": row["id"], "result": result}) }
					switch method {
					case "initialize":
						reply(map[string]string{"codexHome": "/fixture/home", "platformFamily": "unix", "platformOs": "fixture", "userAgent": "fixture"})
					case "initialized":
					case "thread/start":
						reply(map[string]any{"cwd": work, "approvalPolicy": "never", "sandbox": map[string]string{"type": "workspaceWrite"}, "thread": map[string]string{"id": "fixture-thread"}})
					case "turn/start":
						go func() {
							time.Sleep(ackAt)
							reply(map[string]any{"turn": map[string]string{"id": "fixture-turn"}})
							if mode != "late-terminal" {
								return
							}
							time.Sleep(time.Second)
							terminal("foreign-thread", "completed")
							time.Sleep(terminalAt - ackAt - time.Second)
							frame(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "fixture-thread", "turnId": "fixture-turn",
								"item": map[string]string{"type": "agentMessage", "phase": "final_answer", "text": completed}}})
							terminal("fixture-thread", "completed")
						}()
					case "turn/interrupt":
						p := field[object](row, "params")
						deadline, bounded := ctx.Deadline()
						if !bounded || time.Until(deadline) > 2*time.Second || field[string](p, "threadId") != "fixture-thread" || field[string](p, "turnId") != "fixture-turn" {
							return errors.New("interrupt lost its short write deadline or binding")
						}
						interrupted = time.Now()
						if mode == "confirmed-stop" {
							reply(map[string]any{})
							go func() {
								time.Sleep(2500 * time.Millisecond)
								terminal("fixture-thread", "interrupted")
							}()
						}
					default:
						return errors.New("unexpected fixture method")
					}
					return nil
				}}
				a := Adapter{Exec: recordedExec{workerHelp: ports.ProviderCodex, start: func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
					return child, nil
				}},
					Inspector: noSignals{}, Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: exe},
						CodexHome: home, CodexLocalSockets: []string{}}}
				out, err := a.RunWorker(t.Context(), req)
				native := ports.NativeTurn{ThreadID: "fixture-thread", TurnID: "fixture-turn"}
				if err != nil || out.Native == nil || *out.Native != native {
					t.Fatalf("native work failed: %+v %v", out, err)
				}
				wantWrites := []string{"initialize", "initialized", "thread/start", "turn/start"}
				endPhase, terminalStatus := "stream_ended", "completed"
				switch mode {
				case "late-terminal":
					if out.Status != ports.WorkerCompleted || time.Since(start) != terminalAt {
						t.Fatalf("late correlated terminal not accepted at %v: %+v", time.Since(start), out)
					}
				case "confirmed-stop", "unconfirmed-stop":
					wantWrites = append(wantWrites, "turn/interrupt")
					want, elapsed := ports.ErrStopped, 2500*time.Millisecond
					terminalStatus = "interrupted"
					if mode == "unconfirmed-stop" {
						want, elapsed = "TERMINAL_UNVERIFIED", 3*time.Second
						endPhase, terminalStatus = "gap", ""
					}
					if out.FailureCode == nil || *out.FailureCode != want || interrupted.Sub(start) < stopAt ||
						interrupted.Sub(start) > stopAt+time.Second || time.Since(interrupted) != elapsed {
						t.Fatalf("stop result or interrupt lifetime is wrong: %+v, sent=%v elapsed=%v", out, interrupted.Sub(start), time.Since(interrupted))
					}
				}
				if !slices.Equal(writes, wantWrites) {
					t.Fatalf("protocol writes = %v, want %v", writes, wantWrites)
				}
				assertAppServerTurnEvents(t, events, req.Dispatch, native, endPhase, terminalStatus)
			})
		})
	}
}

type observerACPJournal struct {
	ports.ACPJournal
	recorded []ports.ACPReceipt
}

func (j *observerACPJournal) RecordACPReceipt(_ context.Context, r ports.ACPReceipt) error {
	j.recorded = append(j.recorded, r)
	return nil
}

func TestObserverACPReviewWaitsPastOldDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const request = "fixture-request"
		const launch = "01111111-2222-4333-8444-555555555555"
		start := time.Now()
		intent := ports.ACPIntent{RequestID: request}
		identity := map[string]any{"request_id": request, "record_id": request, "launch_id": launch,
			"turn_id": "21111111-2222-4333-8444-555555555555", "session_sha256": strings.Repeat("a", 64), "rpc_id": 7}
		journal := &observerACPJournal{}
		frames := make(chan protocolFrame, 8)
		writes, activities := 0, 0
		child := observerProtocolChild{appChild: &appChild{}, write: func(_ context.Context, row object) error {
			writes++
			if field[string](row, "type") != "start" || field[string](row, "request_id") != request || row["timeout_ms"] != nil || !field[bool](row, "observe_activity") {
				t.Fatalf("unexpected ACP exchange start: %v", row)
			}
			return nil
		}}
		s := acpExchange{wire: &stdio{child: child, frames: frames, limit: 4096},
			intent: intent, launch: &ports.ACPLaunchWitness{LaunchID: launch},
			dispatch: &ports.ACPDispatch{Intent: intent, LaunchID: launch, Native: jsonData(identity)}, acknowledged: true,
			req: ports.ReviewRequest{ACP: journal, Hooks: ports.ProviderHooks{Exec: ports.ExecHooks{Activity: func() { activities++ }}}}}
		go func() {
			defer close(frames)
			var elapsed time.Duration
			for _, when := range []time.Duration{601, 3601, 7201, 86401} {
				at := when * time.Second
				time.Sleep(at - elapsed)
				elapsed = at
				for range 2 {
					frames <- protocolFrame{data: jsonData(map[string]string{"type": "activity", "request_id": request})}
				}
			}
			identity["type"], identity["delivery"], identity["transport"], identity["turn_status"] = "receipt", "finished", "response", "completed"
			identity["cancel_requested"], identity["cancel_written"], identity["cancel_acknowledged"] = false, false, false
			frames <- protocolFrame{data: jsonData(identity)}
			frames <- protocolFrame{data: []byte(`{"type":"done","code":"OK","no_process":false}`)}
		}()
		err := s.exchange(ctx, ACPXConfig{Launcher: "/fixture-launcher", Runtime: "/fixture-runtime"})
		if err != nil || s.done == nil || len(journal.recorded) != 1 || journal.recorded[0].State != ports.EffectApplied ||
			!journal.recorded[0].Accepted || writes != 1 || activities != 10 || time.Since(start) != 86401*time.Second {
			t.Fatalf("late receipt not retained: elapsed=%v writes=%d activity=%d receipt=%+v done=%v err=%v",
				time.Since(start), writes, activities, journal.recorded, s.done, err)
		}
	})
}

func TestObserverSubprocessExecutionOutlivesLegacyDurations(t *testing.T) {
	for _, pipe := range []bool{false, true} {
		for _, stop := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				const prompt = "synthetic-prompt"
				start := time.Now()
				argv := []string{"/fixture/command"}
				stdin := prompt
				if !pipe {
					argv = append(argv, prompt)
					stdin = ""
				}
				group := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 101, Birth: "fixture"}, PGID: 101}
				var observed ports.ProcessGroup
				hooks := ports.ExecHooks{Started: func(g ports.ProcessGroup) error { observed = g; return nil },
					Stop: func(context.Context) (bool, error) { return stop && time.Since(start) >= 86401*time.Second, nil }}
				a := Adapter{Exec: recordedExec{run: func(ctx context.Context, r ports.ExecRequest, h ports.ExecHooks) (ports.ProcessResult, error) {
					if _, ok := ctx.Deadline(); ok || !slices.Equal(r.Argv, argv) || string(r.Stdin) != stdin || !r.NewSession {
						t.Fatalf("subprocess mode or deadline changed: %+v", r)
					}
					if err := h.Started(group); err != nil {
						return ports.ProcessResult{}, err
					}
					for _, delta := range []time.Duration{601, 3000, 3600, 79200} {
						time.Sleep(delta * time.Second)
						if err := ctx.Err(); err != nil {
							return ports.ProcessResult{}, err
						}
						stopped, err := h.Stop(ctx)
						if err != nil {
							return ports.ProcessResult{}, err
						}
						if stopped {
							return ports.ProcessResult{Code: ports.ErrStopped, Cleanup: ports.ProcessExited}, nil
						}
					}
					return ports.ProcessResult{Code: ok, Cleanup: ports.ProcessExited}, nil
				}}}
				got, err := a.run(t.Context(), command(ports.ProcessWorker, "/fixture", nil, argv, stdin), hooks, nil)
				want := ok
				if stop {
					want = ports.ErrStopped
				}
				if err != nil || got.Code != want || observed.Leader != group.Leader || observed.PGID != group.PGID || time.Since(start) != 86401*time.Second {
					t.Fatalf("subprocess boundary failed: got=%+v err=%v elapsed=%v group=%+v", got, err, time.Since(start), observed)
				}
			})
		}
	}
}
