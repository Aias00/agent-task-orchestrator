package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestLongCodexBatchActivityWithV2Result(t *testing.T) {
	req := workerRequest(t, ports.ProviderCodex, ports.WorkerBatch)
	req.Structured, req.CriterionIDs = true, []string{"focused"}
	schema, err := contract.WorkerSchemaFor(req)
	if err != nil {
		t.Fatal(err)
	}
	req.Prompt, err = contract.AgentMessage("worker.dispatch", map[string]any{"result_schema": schema})
	if err != nil {
		t.Fatal(err)
	}
	req.Dispatch.PromptSHA = contract.SHA256([]byte(req.Prompt))
	const receipt = `{"version":2,"type":"worker.result","payload":{
		"status":"completed","summary":"Focused check passed after retry",
		"self_checks":[{"criterion_id":"focused","outcome":"passed"}],"acceptance_suggestions":["focused"]}}`

	now := time.Unix(1800000000, 0)
	var events []ports.Event
	req.Hooks.Event = func(_ context.Context, e ports.ProviderEvent) error {
		if e.Kind != ports.WorkerProtocolActivityEvent {
			return nil
		}
		f := e.Activity
		if f == nil || !f.Valid() || f.Sequence != len(events)+1 || f.Phase == "gap" ||
			f.Dispatch != req.Dispatch.Ref.ID || f.Attempt != req.Dispatch.Run.Attempt || e.Run.RunID != req.Dispatch.Run.RunID {
			t.Fatalf("invalid activity after %d events: %+v", len(events), f)
		}
		detail, err := json.Marshal(f)
		if err != nil || bytes.Contains(detail, []byte("private-")) {
			t.Fatalf("unsafe activity: %s (%v)", detail, err)
		}
		ref := req.Dispatch.Ref
		ref.ID += ports.EventID(f.Sequence)
		events = append(events, ports.Event{Ref: ref, Kind: e.Kind, OccurredAt: now, Detail: detail})
		return nil
	}

	// Replay the batch CLI's two channels in the same dispatch. Only the
	// process boundary is synthetic; RunWorker installs the streaming decoder.
	const calls = ports.WorkerProtocolActivityLimit + 1
	var stdout bytes.Buffer
	fmt.Fprintln(&stdout, `{"type":"thread.started","thread_id":"private-thread"}`)
	fmt.Fprintln(&stdout, `{"type":"turn.started"}`)
	for i := range calls {
		exit := 0
		if i == 0 {
			exit = 1
		}
		fmt.Fprintf(&stdout, `{"type":"item.started","item":{"type":"command_execution","id":"private-%d","command":"private-command"}}`+"\n", i)
		fmt.Fprintf(&stdout, `{"type":"item.completed","item":{"type":"command_execution","id":"private-%d","exit_code":%d}}`+"\n", i, exit)
	}
	fmt.Fprintln(&stdout, `{"type":"turn.completed"}`)
	adapter, fixture := batchAdapter(t, ports.ProviderCodex, stdout.String(), "", 0)
	adapter.Exec = recordedExec{workerHelp: ports.ProviderCodex, run: func(_ context.Context, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
		if hooks.Stdout == nil || string(cmd.Stdin) != req.Prompt {
			t.Fatal("missing activity hook or changed dispatch")
		}
		for chunk := range slices.Chunk(fixture.process.Stdout, 113) {
			hooks.Stdout(chunk)
		}
		hooks.Stdout(nil)
		if err := os.WriteFile(argValue(cmd.Argv, "-o"), []byte(receipt), 0600); err != nil {
			t.Fatal(err)
		}
		return fixture.process, nil
	}}
	got, err := adapter.RunWorker(t.Context(), req)
	if err != nil || !got.Reported || got.ProtocolVersion != ports.AgentProtocolV2 || got.Status != ports.WorkerCompleted ||
		got.Summary != "Focused check passed after retry" || !slices.Equal(got.AcceptanceSuggestions, req.CriterionIDs) ||
		!slices.Equal(got.SelfChecks, []ports.WorkerSelfCheck{{CriterionID: "focused", Outcome: "passed"}}) {
		t.Fatalf("lost structured result: %+v (%v)", got, err)
	}
	if len(events) != 2*calls+2 {
		t.Fatalf("received %d events for %d calls", len(events), calls)
	}
	// The observer sees only the tail. It must recover at an idle boundary
	// and keep the last tool completion as evidence across the turn terminal.
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: req.Dispatch.Run.Task, State: "running"}}
	run := ports.RunRecord{Binding: req.Dispatch.Run, State: ports.RunRunning}
	tail := events[len(events)-ports.WorkerProtocolActivityLimit:]
	s := task.WorkerProtocolSummary(row, run, run.Binding.Attempt, tail, ports.ProcessLive, ports.ProcessExited, nil, now, time.Minute)
	if s == nil || s.Coverage != "complete" || s.Recent == nil || s.Recent.Event != tail[len(tail)-2].Ref.ID {
		t.Fatalf("latest activity in truncated window: %+v", s)
	}
	latest := s.Recent.Fact
	if latest.Sequence != 2*calls+1 || latest.Phase != "completed" || !latest.IdleBoundary ||
		latest.Completed != calls-1 || latest.Failed != 1 {
		t.Fatalf("lost cumulative tool results: %+v", latest)
	}
}
