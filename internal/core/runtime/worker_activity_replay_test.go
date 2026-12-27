package runtime_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestWorkerActivityDurableReplay(t *testing.T) {
	f := newFingerprintFixture(t, 1, "", nil)
	f.executor.Live = f.store
	executable := filepath.Join(f.bin, "synthetic-codex")
	fingerprintMust(t, os.WriteFile(executable, []byte("#!/bin/sh\nexit 1\n"), 0700))
	adapter := provider.Adapter{
		Config: provider.Config{Executables: map[ports.ProviderKind]string{ports.ProviderCodex: executable},
			Env: []string{}, CodexHome: os.Getenv("CODEX_HOME")},
		Exec: fingerprintCheck(func(_ context.Context, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
			out := ports.ProcessResult{ExitCode: new(0), Code: "OK", Cleanup: ports.ProcessExited}
			if cmd.Role == ports.ProcessProbe {
				out.Stdout = []byte("Usage: codex exec --sandbox --json --output-schema --output-last-message")
				return out, nil
			}
			output := slices.Index(cmd.Argv, "-o")
			if output < 0 || output+1 >= len(cmd.Argv) || hooks.Stdout == nil {
				t.Fatal("batch adapter did not attach an output file and stream")
			}
			fingerprintMust(t, os.WriteFile(cmd.Argv[output+1], []byte(`{"status":"blocked","summary":"Synthetic result","blocker":"Fixture constraint","next_step":"Inspect fixture"}`), 0600))
			out.Stdout = []byte(`{"type":"thread.started","thread_id":"private-native-thread"}
{"type":"turn.started"}
{"type":"item.started","item":{"id":"private-native-call","type":"command_execution","command":"private-command"}}
{"type":"item.started","item":{"id":"private-native-call","type":"command_execution","command":"private-command"}}
{"type":"item.completed","item":{"id":"private-native-call","type":"command_execution","exit_code":1,"aggregated_output":"private-tool-output"}}
{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":2}}
`)
			hooks.Stdout(out.Stdout)
			hooks.Stdout(nil)
			return out, nil
		}),
	}
	f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
		save := req.Hooks.Event
		req.Hooks.Event = func(ctx context.Context, e ports.ProviderEvent) error {
			if e.Activity == nil || e.Activity.Phase != "started" {
				return save(ctx, e)
			}
			foreign := e
			foreign.Run.Task.ID = "task-other"
			if err := save(ctx, foreign); err == nil {
				t.Fatal("accepted a foreign task event")
			}
			e.Detail = []byte(`{"raw":"private-provider-detail"}`)
			fingerprintMust(t, save(ctx, e))
			return save(ctx, e)
		}
		result, err := adapter.RunWorker(t.Context(), req)
		fingerprintMust(t, err)
		return result
	})
	row := f.run(t, "blocked", "WORKER_BLOCKED")
	fingerprintMust(t, f.store.EnsureTimelineKeys())
	store, err := sqlite.OpenLocal(t.Context(), f.db, f.codec, "fixture", false, platform.Inspector{})
	fingerprintMust(t, err)
	defer store.Close()
	task := row.Summary.Task
	query := ports.TimelineQuery{RunID: &f.prep.RunID, EventKinds: []string{ports.WorkerProtocolActivityEvent}}
	caller := ports.Caller{Principal: "fixture", Authority: ports.LocalAuthority}
	var seen []ports.TimelineEvent
	var finalCheckpoint *string
	for range 3 {
		page, err := store.RunTimeline(t.Context(), caller, task, task.ID, &query, nil, new(2))
		fingerprintMust(t, err)
		seen = append(seen, page.Events...)
		if !page.HasMore {
			finalCheckpoint = page.CheckpointCursor
			break
		}
		query.PageCursor = page.NextCursor
	}
	if finalCheckpoint == nil || len(seen) != 4 || seen[1].WorkerActivity == nil || seen[2].WorkerActivity == nil ||
		seen[1].WorkerActivity.Call != seen[2].WorkerActivity.Call || seen[2].WorkerActivity.Phase != "failed" ||
		seen[2].Ref.TaskID != task.ID || seen[2].RunID == nil || *seen[2].RunID != f.prep.RunID {
		t.Fatalf("persisted timeline = %+v", seen)
	}
	public := presentation.New().Trace(ports.TraceView{Timeline: &ports.TimelinePage{Events: seen}})
	raw, err := json.Marshal(public)
	fingerprintMust(t, err)
	if strings.Count(string(raw), `"worker_activity"`) != 4 || strings.Contains(string(raw), "private-") {
		t.Fatalf("public trace = %s", raw)
	}
	query.PageCursor = finalCheckpoint
	page, err := store.RunTimeline(t.Context(), caller, task, task.ID, &query, nil, new(2))
	fingerprintMust(t, err)
	if page.Gap != nil || len(page.Events) != 0 {
		t.Fatalf("checkpoint replay = %+v", page)
	}
	events, err := store.Events(t.Context(), task.ID, nil, 200)
	fingerprintMust(t, err)
	count := 0
	for _, event := range events {
		if event.Kind == ports.WorkerProtocolActivityEvent {
			count++
			raw, _ := json.Marshal(event)
			if strings.Contains(string(raw), "private-provider-detail") || !json.Valid(event.Detail) {
				t.Fatalf("private adapter detail persisted: %s", raw)
			}
		}
	}
	if count != 4 {
		t.Fatalf("durable activity count %d", count)
	}
	notices, err := store.NoticeHistory(t.Context(), task.ID)
	fingerprintMust(t, err)
	if len(notices) != 1 || notices[0].Kind != ports.NoticeFailure ||
		!strings.Contains(notices[0].Body, "请核对 worker 阻塞回执和缺失条件") {
		t.Fatalf("terminal notices = %+v", notices)
	}
}
