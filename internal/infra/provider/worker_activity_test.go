package provider

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestCodexAppServerWorkerActivity(t *testing.T) {
	var delivered []ports.WorkerProtocolActivity
	req := ports.WorkerRequest{Dispatch: ports.DispatchIntent{Ref: ports.EventRef{ID: 12}, Run: ports.RunBinding{Attempt: 2}},
		Hooks: ports.ProviderHooks{Event: func(_ context.Context, event ports.ProviderEvent) error {
			if event.Activity != nil {
				if !event.Activity.Valid() || event.Native != nil || len(event.Detail) != 0 {
					t.Fatalf("invalid provider event: %+v", event)
				}
				delivered = append(delivered, *event.Activity)
				if event.Activity.Phase == "waiting" {
					return errors.New("synthetic unavailable journal")
				}
			}
			return nil
		}}}
	s := appServer{req: req, submitted: true, native: ports.NativeTurn{ThreadID: "private-parent", TurnID: "private-turn"}}
	activity := newCodexActivity(t.Context(), req, ports.WorkerAppServer)
	s.activity = activity
	send := func(method, thread, turn string, item map[string]any) {
		t.Helper()
		params := map[string]any{"threadId": thread, "turnId": turn, "item": item}
		if method == "turn/completed" {
			params["turn"] = map[string]any{"id": turn, "status": "completed"}
		}
		row, err := decode(jsonData(map[string]any{"method": method, "params": params}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.receive(t.Context(), row, 0); err != nil {
			t.Fatal(err)
		}
	}
	item := map[string]any{"type": "collabAgentToolCall", "id": "raw-call", "tool": "wait", "senderThreadId": "private-parent",
		"receiverThreadIds": []string{"private-child", "private-child"}, "prompt": "raw-prompt", "status": "inProgress"}
	send("item/started", "private-other", "private-turn", item)
	send("item/started", "private-parent", "replayed-turn", item)
	send("item/started", "private-parent", "private-turn", item)
	send("item/started", "private-parent", "private-turn", item)
	item["status"], item["result"] = "completed", "raw-output"
	send("item/completed", "private-parent", "private-turn", item)
	send("turn/completed", "private-parent", "private-turn", nil)
	send("item/started", "private-parent", "private-turn", map[string]any{"type": "commandExecution", "id": "late"})
	if len(delivered) != 4 || delivered[0].Phase != "stream_started" || delivered[1].Phase != "waiting" ||
		delivered[2].Phase != "completed" || delivered[3].Phase != "stream_ended" {
		t.Fatalf("phases = %+v", delivered)
	}
	start, finish := delivered[1], delivered[2]
	if start.Call != finish.Call || start.Stream != finish.Stream || len(start.Children) != 1 || !slices.Equal(start.Children, finish.Children) ||
		start.Sequence != 2 || finish.Sequence != 3 || start.Attempt != 2 || start.Dispatch != 12 {
		t.Fatalf("native correlation = %+v -> %+v", start, finish)
	}
	body, _ := json.Marshal(delivered)
	for _, raw := range []string{"private-parent", "private-turn", "private-child", "raw-call", "raw-prompt", "raw-output"} {
		if strings.Contains(string(body), raw) {
			t.Fatalf("native value %q disclosed: %s", raw, body)
		}
	}
	s.activity = newCodexActivity(t.Context(), req, ports.WorkerAppServer)
	s.activity.start(s.native.ThreadID, s.native.TurnID)
	send("item/started", "private-parent", "private-turn", item)
	if len(delivered) != 6 || delivered[5].Stream == start.Stream || delivered[5].Call == start.Call ||
		slices.Equal(delivered[5].Children, start.Children) {
		t.Fatal("native identifier reuse survived a new invocation")
	}
}

func TestCodexBatchWorkerActivityFrames(t *testing.T) {
	var facts []ports.WorkerProtocolActivity
	req := ports.WorkerRequest{Dispatch: ports.DispatchIntent{Ref: ports.EventRef{ID: 1}, Run: ports.RunBinding{Attempt: 1}},
		Hooks: ports.ProviderHooks{Event: func(_ context.Context, event ports.ProviderEvent) error {
			facts = append(facts, *event.Activity)
			return nil
		}}}
	a := newCodexActivity(t.Context(), req, ports.WorkerBatch)
	frames := `{"type":"thread.started","thread_id":"batch-thread"}
{"type":"turn.started"}
{"type":"item.started","item":{"type":"command_execution","id":"batch-item","command":"fixture secret command"}}
{"type":"item.completed","item":{"type":"command_execution","id":"batch-item","exit_code":2,"aggregated_output":"raw output"}}
{"type":"turn.completed"}
{"type":"turn.started"}
{"type":"item.started","item":{"type":"command_execution","id":"batch-item"}}
`
	for i := 0; i < len(frames); i += 9 {
		a.stdout([]byte(frames[i:min(i+9, len(frames))]))
	}
	a.stdout(nil)
	if len(facts) != 5 || facts[2].Phase != "failed" || facts[2].Call != facts[1].Call ||
		facts[3].Phase != "stream_ended" || facts[4].Phase != "gap" {
		t.Fatalf("batch evidence = %+v", facts)
	}
	facts = nil
	a = newCodexActivity(t.Context(), req, ports.WorkerBatch)
	a.stdout([]byte(`{"type":"thread.started","thread_id":"batch-thread"}
{"type":"turn.started"}
{"type":"item.started","item":{"type":"mcp_tool_call","id":"fixture-item"}}
{"type":"item.comp`))
	a.stdout(nil)
	if len(facts) != 3 || facts[2].Phase != "gap" {
		t.Fatalf("truncated batch evidence = %+v", facts)
	}
}

func TestCodexWorkerActivityBounded(t *testing.T) {
	var facts []ports.WorkerProtocolActivity
	req := ports.WorkerRequest{Dispatch: ports.DispatchIntent{Ref: ports.EventRef{ID: 1}, Run: ports.RunBinding{Attempt: 1}},
		Hooks: ports.ProviderHooks{Event: func(_ context.Context, event ports.ProviderEvent) error {
			if !event.Activity.Valid() {
				t.Fatalf("invalid bounded event: %+v", event.Activity)
			}
			facts = append(facts, *event.Activity)
			return nil
		}}}
	a := newCodexActivity(t.Context(), req, ports.WorkerAppServer)
	a.start("fixture-thread", "fixture-turn")
	for i := range 2 * ports.WorkerProtocolActivityLimit {
		a.item("item/started", object{"type": jsonData("mcpToolCall"), "id": jsonData(strconv.Itoa(i))})
	}
	a.end()
	maxEvents := ports.WorkerProtocolActivityLimit
	if len(facts) <= maxEvents || len(a.seen) > maxEvents || len(a.pending) >= maxEvents ||
		!a.gapped || facts[len(facts)-1].Phase != "stream_ended" {
		t.Fatalf("bounded activity = %d events, %d item keys", len(facts), len(a.seen))
	}
}

func TestLongCodexDispatchKeepsLatestActivity(t *testing.T) {
	var facts []ports.WorkerProtocolActivity
	req := ports.WorkerRequest{Dispatch: ports.DispatchIntent{Ref: ports.EventRef{ID: 1}, Run: ports.RunBinding{Attempt: 1}}, Hooks: ports.ProviderHooks{Event: func(_ context.Context, e ports.ProviderEvent) error {
		if !e.Activity.Valid() {
			t.Fatalf("invalid %+v", e.Activity)
		}
		facts = append(facts, *e.Activity)
		return nil
	}}}
	a := newCodexActivity(t.Context(), req, ports.WorkerBatch)
	a.start("thread", "")
	for i := range 361 {
		item := object{"type": jsonData("command_execution"), "id": jsonData(strconv.Itoa(i)), "exit_code": jsonData(0)}
		a.item("item.started", item)
		a.item("item.completed", item)
	}
	a.end()
	if len(facts) != 724 || !facts[722].IdleBoundary || facts[723].Completed != 361 || a.gapped || len(a.seen) > 128 {
		t.Fatalf("facts: %d, last %+v", len(facts), facts[len(facts)-1])
	}
}

// Replay only the ordering of the historical batch prefix. No native IDs,
// command text or output. + starts a call, - succeeds, ! fails.
func TestWorkerActivityBatchGapRegression(t *testing.T) {
	const prefix = `
	+0 +1 +2 +3 +4 +5 +6 -0 -2 -1 -4 -3 -5 -6
	+7 +8 +9 +10 +11 +12 -7 -8 -9 -10 -12 -11
	+13 +14 +15 +16 -14 -13 -15 -16
	+17 +18 +19 +20 +21 -17 -18 -19 !20 -21
	+22 +23 +24 +25 -23 -22 -24 -25
	+26 +27 +28 +29 +30 -26 -27 -29 -28 -30
	+31 +32 +33 +34 +35 +36 -33 -31 -32 -34 -35 -36
	+37 +38 +39 +40 +41 +42 !37 -39 -38 -40 -42 -41
	+43 +44 +45 +46 +47 +48 !43 -44 -46 -45 -47 -48
	+49 +50 +51 +52 +53 +54 +55 -50 -49 -51 -52 -53 -54 -55
	+56 +57 +58 +59 +60 +61 -56 -57 -58 -59 -60 -61 +62`
	var last ports.WorkerProtocolActivity
	req := ports.WorkerRequest{Dispatch: ports.DispatchIntent{Ref: ports.EventRef{ID: 1}, Run: ports.RunBinding{Attempt: 1}}, Hooks: ports.ProviderHooks{Event: func(_ context.Context, e ports.ProviderEvent) error {
		if !e.Activity.Valid() || e.Activity.Sequence != last.Sequence+1 || e.Activity.Phase == "gap" {
			t.Fatalf("lost activity: %+v", e.Activity)
		}
		last = *e.Activity
		return nil
	}}}
	a := newCodexActivity(t.Context(), req, ports.WorkerBatch)
	a.start("fixture", "")
	replay := func(sequence string) {
		for _, token := range strings.Fields(sequence) {
			item := object{"type": jsonData("command_execution"), "id": jsonData(token[1:]), "exit_code": jsonData(0)}
			if token[0] == '+' {
				a.item("item.started", item)
				continue
			}
			if token[0] == '!' {
				item["exit_code"] = jsonData(1)
			}
			a.item("item.completed", item)
		}
	}
	replay(prefix)
	if last.Sequence != 126 || last.Completed != 59 || last.Failed != 3 || len(a.pending) != 1 {
		t.Fatalf("prefix %+v", last)
	}
	// Synthetic continuation where the old adapter emitted a gap.
	replay("-62 +63 -63")
	if last.Sequence != 129 || last.Completed != 61 || last.Failed != 3 || !last.IdleBoundary || len(a.pending) != 0 {
		t.Fatalf("continuation %+v", last)
	}
}
