package provider

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

type idleNativeInput struct{ ports.NativeInput }

func (idleNativeInput) Offer(context.Context, ports.RunBinding, ports.NativeTurn) (*ports.LiveInputOffer, error) {
	return nil, nil
}

func TestProgressRequestAfterStopConfirmation(t *testing.T) {
	for _, source := range []string{"run_state", "parent_stop"} {
		t.Run(source, func(t *testing.T) {
			req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
			req.LiveInput = idleNativeInput{}
			synctest.Test(t, func(t *testing.T) {
				frames := make(chan []byte, 4)
				send := func(row any) { frames <- append(jsonData(row), '\n') }
				var launches, turns, reminders, terminals, reads int
				var checking bool
				req.Hooks.Event = func(_ context.Context, e ports.ProviderEvent) error {
					if e.Kind == "native_turn_terminal" {
						terminals++
					}
					return nil
				}
				req.Hooks.WorkerGuidance = func() string {
					if reminders != 0 {
						return ""
					}
					checking = true
					return "Report progress"
				}
				req.Hooks.Exec.Stop = func(ctx context.Context) (bool, error) {
					if !checking {
						return false, nil
					}
					reads++
					call, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					if reads == 1 {
						if source == "parent_stop" {
							time.Sleep(time.Second) // Run read and parent read share one short call.
						}
						<-call.Done()
						return false, call.Err()
					}
					time.Sleep(time.Second)
					return false, call.Err()
				}
				child := observerProtocolChild{appChild: &appChild{}, stdoutFrames: frames, write: func(ctx context.Context, row object) error {
					reply := func(result any) { send(map[string]any{"id": row["id"], "result": result}) }
					switch method := field[string](row, "method"); method {
					case "initialize":
						reply(map[string]string{"codexHome": "/fixture/home", "platformFamily": "unix", "platformOs": "fixture", "userAgent": "fixture"})
					case "initialized":
					case "thread/start":
						reply(map[string]any{"cwd": req.Worktree, "approvalPolicy": "never", "sandbox": map[string]string{"type": "workspaceWrite"}, "thread": map[string]string{"id": "thread"}})
					case "turn/start":
						turns++
						reply(map[string]any{"turn": map[string]string{"id": "turn"}})
					case "turn/steer":
						reminders++
						checking = false
						end, ok := ctx.Deadline()
						params := field[object](row, "params")
						if ctx.Err() != nil || !ok || time.Until(end) != 2*time.Second || field[string](params, "expectedTurnId") != "turn" {
							return errors.New("reminder lost its live bounded write or original turn")
						}
						send(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "thread", "turnId": "turn",
							"item": map[string]string{"type": "agentMessage", "phase": "final_answer", "text": completed}}})
						send(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread",
							"turn": map[string]string{"id": "turn", "status": "completed"}}})
					default:
						return errors.New("unexpected RPC " + method)
					}
					return nil
				}}
				a := Adapter{Inspector: noSignals{}, Exec: recordedExec{start: func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
					launches++
					return child, nil
				}}}
				out, err := a.runAppServer(t.Context(), req, "fixture", platform.SocketGrant{})
				if err != nil || out.Status != ports.WorkerCompleted || out.Native == nil || out.Native.TurnID != "turn" ||
					launches != 1 || turns != 1 || reminders != 1 || terminals != 1 || reads != 2 {
					t.Fatalf("result=%+v err=%v launches=%d turns=%d reminders=%d terminals=%d reads=%d", out, err, launches, turns, reminders, terminals, reads)
				}
			})
		})
	}
}

func TestControlReadAndExecutionDeadlineCodes(t *testing.T) {
	ctx := context.WithoutCancel(t.Context())
	checks := 0
	s := appServer{submitted: true}
	s.req.Hooks.Exec.Stop = func(context.Context) (bool, error) {
		checks++
		return false, context.DeadlineExceeded
	}
	err := s.pollStop(ctx)
	if !errors.Is(err, platform.ErrStopObservation) || checks != 2 {
		t.Fatalf("control reads=%d error=%v", checks, err)
	}
	out := s.failure(err)
	if out.Reported || out.FailureCode == nil || *out.FailureCode != ports.ErrExecutionUnknown {
		t.Fatalf("unreported turn=%+v", out)
	}
	exit := -9
	result := ports.ProcessResult{ExitCode: &exit, Code: platform.ProcessError, Cleanup: ports.ProcessExited}
	if got := executionCode(result, err); got != ports.ErrExecutionUnknown {
		t.Fatalf("short control read classified as %s", got)
	}
	if got := executionCode(result, context.DeadlineExceeded); got != processTimeout {
		t.Fatalf("real deadline classified as %s", got)
	}
	writeErr := errors.Join(context.Canceled, context.DeadlineExceeded)
	if got := executionCode(result, writeErr); got != ports.ErrExecutionUnknown {
		t.Fatalf("failed shutdown write classified as %s", got)
	}
	result.Cleanup = ports.ProcessUnknown
	if got := executionCode(result, err); got != ports.ErrCleanupBlocked {
		t.Fatalf("lost cleanup fence: %s", got)
	}
}

type controlDSHChild struct {
	observerProtocolChild
	reaps int
}

func (c *controlDSHChild) Write(context.Context, []byte) error { return nil }

func (c *controlDSHChild) Reap(ctx context.Context) (ports.ProcessResult, error) {
	c.reaps++
	return c.appChild.Reap(ctx)
}

func TestDSHStopControlFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		want  ports.ErrorCode
		reads int
	}{
		{"lost_owner", &ports.APIError{Code: ports.ErrBindingChanged}, ports.ErrBindingChanged, 1},
		{"window_expired", &ports.APIError{Code: ports.ErrExecutionUnknown}, ports.ErrExecutionUnknown, 1},
		{"shutdown_write", errors.Join(context.Canceled, context.DeadlineExceeded), ports.ErrExecutionUnknown, 1},
		{"persistent", context.DeadlineExceeded, ports.ErrExecutionUnknown, 2},
		{"explicit_stop", nil, ports.ErrStopped, 1},
	} {
		for _, phase := range []string{"stream", "after_eof"} {
			t.Run(phase+"/"+tc.name, func(t *testing.T) {
				req := workerRequest(t, ports.ProviderDSH, ports.WorkerBatch)
				if err := os.Mkdir(req.RuntimeDir, 0700); err != nil {
					t.Fatal(err)
				}
				frames := make(chan []byte)
				if phase == "after_eof" {
					close(frames)
				}
				child := &controlDSHChild{observerProtocolChild: observerProtocolChild{appChild: &appChild{}, stdoutFrames: frames}}
				a := Adapter{Inspector: noSignals{}, Exec: recordedExec{start: func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
					return child, nil
				}}, Sandbox: migrationSandbox{prepare: func(_ ports.SandboxRequest, req ports.ExecRequest) (ports.SandboxedExec, error) {
					return ports.SandboxedExec{Exec: req}, nil
				}}}
				reads := 0
				req.Hooks.Exec.Stop = func(context.Context) (bool, error) {
					if phase == "after_eof" && reads == 0 {
						reads++
						return false, nil
					}
					reads++
					return tc.err == nil, tc.err
				}
				cfg := DSHConfig{APIKeyEnv: "DSH_FIXTURE", BaseURL: dshBaseURL}
				out, err := a.executeDSH(t.Context(), req, cfg, DSHModel{Provider: dshProvider, Model: "fixture"}, migrationDSHSecret)
				wantReads := tc.reads
				if phase == "after_eof" {
					wantReads++
				}
				if err != nil || out.Status != ports.WorkerBlocked || out.Reported || out.FailureCode == nil || *out.FailureCode != tc.want ||
					reads != wantReads || child.reaps != 1 {
					t.Fatalf("result=%+v err=%v reads=%d reaps=%d", out, err, reads, child.reaps)
				}
			})
		}
	}
}
