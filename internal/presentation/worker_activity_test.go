package presentation

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func TestWatchdogWorkerActivityEncoding(t *testing.T) {
	start, sampled, now := time.Unix(90, 0), time.Unix(100, 0), time.Unix(101, 0)
	binding := ports.TaskBinding{ID: "task-fixture", Generation: new(ports.Generation(2))}
	runBinding := ports.RunBinding{Task: binding, RunID: "run-fixture"}
	evidence := &ports.WorkerActivityEvidence{Event: 12, At: sampled.Add(-time.Second), Fact: ports.WorkerProtocolActivity{
		Attempt: 1, Dispatch: 9, Sequence: 2, Transport: ports.WorkerAppServer, Phase: "waiting", Tool: "native_agent",
		Stream: strings.Repeat("a", 32), Call: strings.Repeat("b", 32), Children: []string{strings.Repeat("c", 32)},
	}}
	active := ports.WorkerActivitySummary{Run: runBinding.RunID, Attempt: 1, Coverage: "open", State: "active",
		Basis: "worker_output", Next: "observe", Pending: new(0)}
	waiting := ports.WorkerActivitySummary{Run: runBinding.RunID, Attempt: 1, Coverage: "open", State: "waiting_tool",
		Basis: "provider_item", WaitFor: "provider_tool", Next: "inspect_trace", Pending: new(1), Recent: evidence, Waiting: evidence}
	gap := ports.WorkerActivitySummary{Run: runBinding.RunID, Attempt: 1, Coverage: "partial", State: "unknown",
		Basis: "activity_gap", Next: "inspect_trace", Recent: evidence}
	exited := ports.WorkerActivitySummary{Run: runBinding.RunID, Attempt: 1, Coverage: "complete", State: "exited",
		Basis: "run_settlement", Next: "inspect_status"}

	for _, tc := range []struct {
		name     string
		activity *ports.WorkerActivitySummary
		alter    func(*ports.WatchdogSample, map[string]any)
		want     *ports.WorkerActivitySummary
		state    string
	}{
		{name: "active", activity: &active, want: &active, state: "observing"},
		{name: "waiting_tool", activity: &waiting, want: &waiting, state: "observing"},
		{name: "gap", activity: &gap, want: &gap, state: "observing"},
		{name: "terminal", activity: &exited, want: &exited, state: "settled"},
		{name: "historical_without_activity", state: "observing"},
		{name: "wrong_activity_run", activity: &waiting, state: "observing", alter: func(_ *ports.WatchdogSample, a map[string]any) {
			a["run_id"] = "run-foreign"
		}},
		{name: "wrong_sample_run", activity: &waiting, state: "awaiting_sample", alter: func(sample *ports.WatchdogSample, _ map[string]any) {
			other := runBinding
			other.RunID = "run-foreign"
			sample.Run = &other
		}},
		{name: "wrong_generation", activity: &waiting, state: "awaiting_sample", alter: func(sample *ports.WatchdogSample, _ map[string]any) {
			sample.Task.Generation = new(ports.Generation(1))
		}},
		{name: "stale_sample", activity: &waiting, state: "stale", alter: func(sample *ports.WatchdogSample, _ map[string]any) {
			sample.At = sampled.Add(-4 * time.Minute)
		}},
		{name: "invalid_guidance", activity: &waiting, state: "observing", alter: func(_ *ports.WatchdogSample, a map[string]any) {
			a["next_step"] = "private-guidance-fixture"
		}},
		{name: "future_evidence", activity: &waiting, state: "observing", alter: func(_ *ports.WatchdogSample, a map[string]any) {
			a["recent"].(map[string]any)["at"] = now
		}},
		{name: "private_fields", activity: &waiting, want: &waiting, state: "observing", alter: func(_ *ports.WatchdogSample, a map[string]any) {
			a["prompt"] = "private-prompt-fixture"
			a["waiting"].(map[string]any)["fact"].(map[string]any)["output"] = "private-output-fixture"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := ports.TaskRecord{Summary: ports.TaskSummary{Task: binding, State: "running"}, Revision: 4}
			run := &ports.RunRecord{Binding: runBinding, State: ports.RunRunning}
			report := ports.ObserverReport{Current: true, StartedAt: &start, Heartbeat: &now}
			if tc.state == "settled" {
				row.Summary.State, run.State, report = "completed", ports.RunSettled, ports.ObserverReport{}
			}
			sample := &ports.WatchdogSample{Task: binding, Run: &runBinding, Revision: row.Revision, At: sampled,
				State: ports.ObservationWitnessed}
			detail := map[string]any{"status": row.Summary.State, "execution": "active", "observer_started_at": 90, "interval_seconds": 30}
			if tc.activity != nil {
				var raw map[string]any
				data, err := json.Marshal(tc.activity)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &raw); err != nil {
					t.Fatal(err)
				}
				if tc.alter != nil {
					tc.alter(sample, raw)
				}
				detail["worker_activity"] = raw
			}
			var err error
			sample.Detail, err = json.Marshal(detail)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := contract.Encode(Watchdog(row, run, sample, nil, report, now))
			if err != nil {
				t.Fatalf("encode watchdog: %v", err)
			}
			// Check both the host document and the status projector used for node reads.
			projected := New().Status(ports.StatusView{Task: row.Summary, Run: run,
				Document: append(append([]byte(`{"watchdog":`), doc...), '}')})
			for _, body := range []json.RawMessage{doc, projected["watchdog"].(json.RawMessage)} {
				var wire struct {
					State       string `json:"state"`
					Observation struct {
						Current  bool            `json:"current"`
						Activity json.RawMessage `json:"worker_activity"`
					} `json:"observation"`
				}
				if err := json.Unmarshal(body, &wire); err != nil {
					t.Fatal(err)
				}
				if wire.State != tc.state || wire.Observation.Current != (tc.state == "observing") {
					t.Fatalf("watchdog qualification: %s", body)
				}
				if tc.want == nil {
					if wire.Observation.Activity != nil {
						t.Fatalf("unexpected worker activity: %s", wire.Observation.Activity)
					}
				} else {
					want, err := json.Marshal(tc.want)
					if err != nil {
						t.Fatal(err)
					}
					var gotFields, wantFields map[string]any
					if json.Unmarshal(wire.Observation.Activity, &gotFields) != nil ||
						json.Unmarshal(want, &wantFields) != nil || !reflect.DeepEqual(gotFields, wantFields) {
						t.Fatalf("worker activity = %s, want %s", wire.Observation.Activity, want)
					}
				}
			}
		})
	}
}

func TestWorkerActivityCorrelation(t *testing.T) {
	now := time.Now()
	binding := ports.TaskBinding{ID: "task-fixture"}
	run := ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: "run-fixture"}, State: ports.RunRunning}
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: binding, State: "running"}}
	stream, call := strings.Repeat("a", 32), strings.Repeat("b", 32)
	event := func(id ports.EventID, seq int, phase, tool, ref string) ports.Event {
		t.Helper()
		fact := ports.WorkerProtocolActivity{Attempt: 1, Dispatch: 9, Sequence: seq, Transport: ports.WorkerAppServer,
			Stream: stream, Phase: phase, Tool: tool, Call: ref}
		detail, err := json.Marshal(fact)
		if err != nil {
			t.Fatal(err)
		}
		return ports.Event{Ref: ports.EventRef{SourceInstance: "source", TaskID: binding.ID, RunID: &run.Binding.RunID, ID: id},
			Kind: ports.WorkerProtocolActivityEvent, OccurredAt: now, Detail: detail}
	}
	open := event(10, 1, "stream_started", "", "")
	start := event(12, 2, "started", "mcp", call)
	done := event(15, 3, "failed", "mcp", call)
	end := event(16, 4, "stream_ended", "", "")
	summary := func(events ...ports.Event) *ports.WorkerActivitySummary {
		return task.WorkerProtocolSummary(row, run, 1, events, ports.ProcessLive, ports.ProcessLive, nil, now, time.Minute)
	}
	foreign := done
	foreign.Ref.TaskID = "task-foreign"
	recovery := done
	recovery.Ref.RunID = new(ports.RunID("run-recovered"))
	previous := done
	previous.Detail = []byte(strings.Replace(string(done.Detail), `"attempt":1`, `"attempt":2`, 1))
	wait := summary(start, foreign, open, start, recovery, previous)
	if wait.State != "waiting_tool" || wait.Waiting == nil || wait.Waiting.Event != 12 || wait.Pending == nil || *wait.Pending != 1 {
		t.Fatalf("replayed and unrelated frames affected wait: %+v", wait)
	}
	if got := summary(end, done, start, open, done); got.Waiting != nil || got.State != "active" ||
		got.Coverage != "complete" || got.Recent == nil || got.Recent.Fact.Phase != "failed" {
		t.Fatalf("terminal replay = %+v", got)
	}
	if got := summary(open, done); got.State != "unknown" || got.Coverage != "partial" {
		t.Fatalf("missing sequence = %+v", got)
	}
	missingEnd := event(16, 3, "stream_ended", "", "")
	if got := summary(open, start, missingEnd); got.State != "unknown" || got.Coverage != "partial" || got.Waiting != nil {
		t.Fatalf("missing item ending = %+v", got)
	}
	early, late := event(11, 2, "completed", "mcp", call), event(12, 3, "started", "mcp", call)
	if got := summary(late, open, early); got.State != "unknown" || got.Waiting != nil {
		t.Fatalf("out-of-order terminal was reopened: %+v", got)
	}
	newTurn := start
	newTurn.Detail = []byte(strings.Replace(string(start.Detail), stream, strings.Repeat("c", 32), 1))
	if got := summary(open, newTurn, done); got.State != "unknown" || got.Waiting != nil {
		t.Fatalf("cross-stream reuse was paired: %+v", got)
	}
	if got := summary(); got.State != "live_quiet" || got.Coverage != "unavailable" {
		t.Fatalf("quiet live process = %+v", got)
	}
	elapsed := task.WorkerProtocolSummary(row, run, 1, []ports.Event{open, start}, ports.ProcessLive, ports.ProcessLive, nil,
		now.Add(3*time.Minute), time.Minute)
	if elapsed.State != "unknown" || elapsed.Basis != "tool_end_unobserved" {
		t.Fatalf("expired tool evidence = %+v", elapsed)
	}
	run.State, row.Summary.State, run.Outcome = ports.RunSettled, "waiting_input", new("waiting_input")
	if got := summary(open, start); got.State != "waiting_human" || got.WaitFor != "task_question" || got.Coverage != "partial" {
		t.Fatalf("human wait = %+v", got)
	}
	run.Reason = new(ports.ErrorCode("WORKER_BLOCKED"))
	row.Summary.State, row.Summary.Blocker = "blocked", run.Reason
	if got := summary(open, start); got.State != "blocked" || got.Reason != "worker_reported_blocker" || got.Next != "inspect_worker_blocker" {
		t.Fatalf("settled block = %+v", got)
	}
	row.Summary.State = "completed"
	if got := summary(open, start); got.State != "exited" || got.Waiting != nil {
		t.Fatalf("exit = %+v", got)
	}
}

func TestWorkerActivityDisclosure(t *testing.T) {
	now := time.Now()
	run := ports.RunID("run-fixture")
	fact := ports.WorkerProtocolActivity{Attempt: 2, Dispatch: 4, Sequence: 2, Transport: ports.WorkerAppServer,
		Stream: strings.Repeat("a", 32), Phase: "waiting", Tool: "native_agent", Call: strings.Repeat("b", 32),
		Children: []string{strings.Repeat("c", 32)}}
	raw, _ := json.Marshal(fact)
	private := []string{"/private/fixture", "opaque-native-session-fixture", "credential-fixture"}
	extra := string(raw[:len(raw)-1]) + `,"path":"/private/fixture","thread_id":"opaque-native-session-fixture","output":"credential-fixture"}`
	event := ports.Event{Kind: ports.WorkerProtocolActivityEvent, Detail: []byte(extra), OccurredAt: now,
		Ref: ports.EventRef{ID: 8, RunID: &run, TaskID: "task-fixture"}}
	assertClean := func(raw []byte) {
		t.Helper()
		for _, secret := range private {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("private value in projection: %s", raw)
			}
		}
	}
	legacy := publicTraceDetail(event)
	assertClean(legacy)
	if !slices.Equal(legacy, raw) {
		t.Fatalf("safe legacy detail = %s", legacy)
	}
	entry := ports.TimelineEvent{ID: 8, RunID: &run, Kind: event.Kind, WorkerActivity: &fact,
		Ref: ports.TimelineRef{RunID: &run, TaskID: event.Ref.TaskID, EventID: 8}}
	data, _ := json.Marshal(timelineFields(ports.TimelinePage{Events: []ports.TimelineEvent{entry}, Event: &entry}))
	assertClean(data)
	if strings.Count(string(data), `"worker_activity"`) != 2 {
		t.Fatalf("exact and paged activity: %s", data)
	}

	evidence := &ports.WorkerActivityEvidence{Fact: fact, At: now, Event: 8}
	s := ports.WorkerActivitySummary{Run: run, Attempt: 2, State: "waiting_tool", Coverage: "open", Basis: "provider_item",
		Recent: evidence, Waiting: evidence, Pending: new(1), WaitFor: "provider_tool", Next: "inspect_trace"}
	observe := func() *ports.WorkerActivitySummary {
		t.Helper()
		body, _ := json.Marshal(s)
		return publicWorkerActivity(body, run, now)
	}
	if got := observe(); got == nil || got.Waiting == nil || got.Waiting.Fact.Children[0] != fact.Children[0] {
		t.Fatalf("safe observer projection = %+v", got)
	}
	body, _ := json.Marshal(s)
	body = append(body[:len(body)-1], `,"prompt":"credential-fixture"}`...)
	watched, _ := json.Marshal(map[string]any{"observation": map[string]any{
		"sampled_at": unixTime(now), "worker_activity": json.RawMessage(body),
	}})
	current := &ports.RunRecord{Binding: ports.RunBinding{RunID: run}}
	projected := publicWatchdogWorkerActivity(watched, current)
	assertClean(projected)
	if !strings.Contains(string(projected), `"waiting_for":"provider_tool"`) {
		t.Fatalf("status lost safe activity: %s", projected)
	}
	current.Binding.RunID = "run-different"
	if projected := publicWatchdogWorkerActivity(watched, current); strings.Contains(string(projected), `"worker_activity"`) {
		t.Fatalf("status retained a foreign run: %s", projected)
	}
	s.Next = private[0]
	if observe() != nil {
		t.Fatal("observer accepted arbitrary guidance")
	}
	fact.Children = private[:1]
	if publicTimelineEvent(entry).WorkerActivity != nil {
		t.Fatal("timeline accepted a raw native child identifier")
	}
	event.Detail, _ = json.Marshal(fact)
	if publicTraceDetail(event) != nil {
		t.Fatal("legacy trace accepted a raw native child identifier")
	}
}
