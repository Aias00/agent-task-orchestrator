package runtime

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

// Drive the adapter across both cleanup fences using an in-memory bridge.
// It returns a delivery receipt only after it has received STOP for the
// acknowledged dispatch. Reap invokes the actual DAG exit hook.
type observationBridge struct {
	ports.Exec
	ports.ChildProcess
	ports.ACPJournal
	ports.ProcessInspector
	hooks                                   ports.ExecHooks
	frames                                  chan []byte
	request                                 ports.RequestID
	dispatches, stops                       int
	acknowledged, delivered, reaped, closed bool
	delivery                                string
	cleanup                                 ports.ProcessDisposition
}

func (b *observationBridge) Start(ctx context.Context, _ ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, error) {
	b.hooks = hooks
	g := b.Group()
	if err := hooks.Started(g); err != nil {
		return nil, err
	}
	hooks.Dispatched(g.Leader)
	return b, nil
}

func (*observationBridge) Group() ports.ProcessGroup {
	return ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 41, Birth: "bridge"}, PGID: 41}
}

func (b *observationBridge) Write(_ context.Context, data []byte) error {
	var cmd struct{ Type, For string }
	if err := json.Unmarshal(data, &cmd); err != nil {
		return err
	}
	const launch = "11111111-2222-4333-8444-555555555555"
	send := func(o map[string]any) {
		row, _ := json.Marshal(o)
		b.frames <- append(row, '\n')
	}
	row := map[string]any{"request_id": b.request, "record_id": b.request, "launch_id": launch,
		"turn_id": "21111111-2222-4333-8444-555555555555", "session_sha256": strings.Repeat("a", 64), "rpc_id": 1}
	switch cmd.Type {
	case "start":
		send(map[string]any{"type": "launch", "launch_id": launch, "pid": 42, "group_id": 42})
	case "ack":
		if cmd.For == "launch" {
			row["type"] = "dispatch"
			send(row)
		} else {
			b.acknowledged = true
		}
	case "stop":
		b.stops++
		row["type"], row["delivery"], row["transport"], row["turn_status"] = "receipt", b.delivery, "response", "cancelled"
		if b.delivery == "unknown" {
			row["transport"] = "no_response"
		}
		row["cancel_requested"], row["cancel_written"], row["cancel_acknowledged"] = true, true, false
		send(row)
		send(map[string]any{"type": "done", "code": ports.ErrStopped, "no_process": false})
		close(b.frames)
	}
	return nil
}

func (b *observationBridge) ReadStdout(ctx context.Context, buf []byte) (int, error) {
	select {
	case row, ok := <-b.frames:
		if !ok {
			return 0, io.EOF
		}
		return copy(buf, row), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (*observationBridge) ReadStderr(context.Context, []byte) (int, error) { return 0, io.EOF }
func (*observationBridge) CloseInput() error                               { return nil }
func (b *observationBridge) Reap(ctx context.Context) (ports.ProcessResult, error) {
	b.reaped = true
	b.hooks.Reaped(ctx, b.Group().Leader, true)
	return ports.ProcessResult{Cleanup: ports.ProcessExited}, nil
}

func (*observationBridge) Identify(_ context.Context, pid int) (ports.ProcessIdentity, error) {
	return ports.ProcessIdentity{PID: pid, Birth: "native"}, nil
}
func (b *observationBridge) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	parent := b.Group().Leader.PID
	return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessLive, GroupID: &id.PID, ParentPID: &parent}, nil
}
func (b *observationBridge) Members(ctx context.Context, pid int) ([]ports.ProcessIdentity, error) {
	id, _ := b.Identify(ctx, pid)
	return []ports.ProcessIdentity{id}, nil
}
func (b *observationBridge) StopOwnedGroup(context.Context, ports.ProcessGroup, time.Duration) (ports.ProcessDisposition, error) {
	return b.cleanup, nil
}

func (*observationBridge) UnsettledACP(context.Context, ports.TaskID) (*ports.ACPReceipt, error) {
	return nil, nil
}
func (b *observationBridge) BeginACP(_ context.Context, intent ports.ACPIntent) error {
	b.request = intent.RequestID
	return nil
}
func (*observationBridge) RecordACPLaunch(context.Context, ports.ACPIntent, ports.ACPLaunchWitness) error {
	return nil
}
func (b *observationBridge) AuthorizeACPDispatch(context.Context, ports.ACPDispatch) error {
	b.dispatches++
	return nil
}
func (*observationBridge) WithACPAck(ctx context.Context, _ ports.ACPDispatch, _ string, write func(context.Context) error) error {
	return write(ctx)
}
func (b *observationBridge) RecordACPReceipt(_ context.Context, receipt ports.ACPReceipt) error {
	b.delivered = receipt.Accepted && receipt.State == ports.EffectApplied
	return nil
}
func (b *observationBridge) RecordACPCleanup(_ context.Context, id ports.RequestID, d ports.ProcessDisposition, closed bool) error {
	b.closed = id == b.request && d == ports.ProcessExited && closed && b.reaped
	return nil
}

func TestDAGParentStopAfterACPReceipt(t *testing.T) {
	for _, want := range []ports.ErrorCode{ports.ErrStopped, ports.ErrACPXDeliveryUnknown, ports.ErrCleanupBlocked} {
		t.Run(string(want), func(t *testing.T) {
			bridge := &observationBridge{frames: make(chan []byte, 4), delivery: "finished", cleanup: ports.ProcessExited}
			if want == ports.ErrACPXDeliveryUnknown {
				bridge.delivery = "unknown"
			}
			if want == ports.ErrCleanupBlocked {
				bridge.cleanup = ports.ProcessUnknown
			}
			parent, generation := ports.TaskID("parent"), ports.Generation(1)
			binding := ports.RunBinding{RunID: "run-fixture", Owner: "owner", Task: ports.TaskBinding{ParentID: &parent, Generation: &generation}}
			tx := &observationLedger{}
			rows := observationRows{run: func(context.Context) (ports.RunRecord, error) {
				return ports.RunRecord{State: ports.RunRunning, Binding: binding, Child: tx.child}, nil
			}}
			var polls int
			engine := &Executor{Rows: rows, Runs: tx, Inspector: bridge, ParentStopped: func(context.Context, ports.TaskID) (bool, error) {
				if !bridge.acknowledged {
					return false, nil
				}
				polls++
				if polls == 1 {
					return false, context.DeadlineExceeded
				}
				return true, nil
			}}
			r := execution{engine: engine, binding: binding, path: t.TempDir()}
			r.prep.Task = binding.Task
			fixture := filepath.Join(t.TempDir(), "fixture")
			if err := os.WriteFile(fixture, nil, 0700); err != nil {
				t.Fatal(err)
			}
			a := provider.Adapter{Exec: bridge, Inspector: bridge, Config: provider.Config{Env: []string{}, ACPX: &provider.ACPXConfig{
				Node: fixture, Runtime: fixture, Launcher: fixture}}}
			req := ports.ReviewRequest{SessionMode: "fresh_only", Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "runtime"),
				Agent: ports.AgentSelection{Kind: ports.ProviderACPX}, Binding: ports.ReviewerRequestBinding{Run: binding}, ACP: bridge, Hooks: r.hooks(t.Context())}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := a.RunReview(ctx, req)
			if err != nil || res.Code != want || bridge.dispatches != 1 || bridge.stops != 1 || !bridge.reaped ||
				bridge.delivered != (want != ports.ErrACPXDeliveryUnknown) || bridge.closed != (want != ports.ErrCleanupBlocked) {
				t.Fatalf("review=%+v err=%v dispatches=%d stops=%d delivery=%v reaped=%v closed=%v", res, err, bridge.dispatches, bridge.stops, bridge.delivered, bridge.reaped, bridge.closed)
			}
			if want == ports.ErrStopped && (polls != 3 || !r.descendants.reaped || r.stopObservation == nil || r.stopObservation.recovered) {
				t.Fatalf("final STOP check polls=%d reaped=%v observation=%+v", polls, r.descendants.reaped, r.stopObservation)
			}
		})
	}
}
