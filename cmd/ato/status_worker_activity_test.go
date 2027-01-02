package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestStatusWorkerActivityRoundTrip(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	t.Setenv("ATO_REPO_ALIAS", "")
	t.Setenv("ATO_REPO_KEY", "")
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(ctx, layout.TasksDB))
	requireNoError(t, sqlite.InitializeRequests(ctx, layout.RequestsDB))

	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, contract.Codec{}, "local", false)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, store.Close()) })
	taskID := ports.TaskID("task-00000000000000000000000000000001")
	runID := ports.RunID("run-00000000000000000000000000000001")
	repo := ports.Repository{Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}
	binding := ports.TaskBinding{ID: taskID, Kind: ports.StandaloneTask, Repository: repo}
	specDoc := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Base: ports.GitOID(strings.Repeat("1", 40)), Document: specDoc, Digest: contract.SHA256(specDoc)}
	worktree := ports.Worktree{Task: binding, Base: spec.Base, Ref: "ato/" + string(taskID), Path: filepath.Join(root, "checkout")}
	_, err = store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &worktree,
	}, Run: &ports.RunPreparation{Task: binding, RunID: runID, Kind: ports.RunInitial, Frozen: spec}})
	requireNoError(t, err)
	identity, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	requireNoError(t, err)
	run, err := store.ClaimRun(ctx, ports.RunClaim{TaskID: taskID, RunID: runID, Identity: identity})
	requireNoError(t, err)
	requireNoError(t, store.SaveProgress(ctx, ports.RunProgress{Run: run.Binding,
		Stage: json.RawMessage(`{"stage_id":"implement","turn":1}`)}))

	exe, err := os.Executable()
	requireNoError(t, err)
	call := func(t *testing.T, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, append([]string{"--ato-cli-fixture"}, args...)...)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ato %v: %v\n%s", args, err, out)
		}
		if bytes.Contains(out, []byte("private-output-fixture")) || bytes.Contains(out, []byte("private-prompt-fixture")) ||
			bytes.Contains(out, []byte("/private/worker-fixture")) {
			t.Fatalf("ato %v exposed private data: %s", args, out)
		}
		return out
	}
	replyData := func(t *testing.T, raw []byte) json.RawMessage {
		t.Helper()
		reply := value[envelope.Result](t, raw)
		if !reply.OK || reply.Error != nil {
			t.Fatalf("unsuccessful response: %s", raw)
		}
		return reply.Data
	}
	type statusData struct {
		ID     ports.TaskID    `json:"task_id"`
		State  ports.TaskState `json:"status"`
		Active struct {
			Run   ports.RunID    `json:"run_id"`
			Phase ports.RunState `json:"state"`
		} `json:"active_run"`
		Watchdog struct {
			State       string `json:"state"`
			Observation struct {
				Current  bool                         `json:"current"`
				Activity *ports.WorkerActivitySummary `json:"worker_activity"`
			} `json:"observation"`
		} `json:"watchdog"`
	}
	// The activity must fall between the run claim and the watchdog sample.
	started := time.Now().UTC()
	before := value[statusData](t, replyData(t, call(t, "status", string(taskID))))
	if before.State != "running" || before.Watchdog.State != "not_observed" || before.Watchdog.Observation.Activity != nil {
		t.Fatalf("unexpected status before the sample: %+v", before)
	}

	row, target, err := store.WatchdogTarget(ctx, taskID)
	requireNoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	detail, err := json.Marshal(map[string]any{
		"execution": "active", "stage": "implement", "observer_started_at": record.Unix(started), "interval_seconds": 30,
		"worker_activity": map[string]any{
			"run_id": runID, "attempt": 1, "state": "unknown", "coverage": "partial", "basis": "activity_gap",
			"next_step": "inspect_trace", "prompt": "private-prompt-fixture", "path": "/private/worker-fixture",
			"recent": map[string]any{
				"event_id": 12, "at": started,
				"fact": map[string]any{"dispatch_id": 9, "attempt": 1, "sequence": 126, "transport": ports.WorkerBatch,
					"stream": strings.Repeat("a", 32), "phase": "completed", "tool": "command", "call": strings.Repeat("b", 32),
					"output": "private-output-fixture"},
			},
		},
	})
	requireNoError(t, err)
	requireNoError(t, store.SaveWatchdog(ctx, ports.WatchdogSample{Task: row.Summary.Task, Run: &target.Binding,
		Revision: row.Revision, At: now, State: ports.ObservationWitnessed, Detail: detail}, nil))
	observer, err := json.Marshal(map[string]any{"database": layout.TasksDB, "started_at": record.Unix(started),
		"heartbeat": record.Unix(now), "pid": identity.PID, "pid_identity": identity.Birth})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(layout.StateRoot, "observer.json"), observer, 0600))
	report, err := layout.ObserverStatus(ctx)
	requireNoError(t, err)
	if !report.Current {
		t.Fatalf("fixture observer is not current: %+v", report)
	}

	t.Run("status", func(t *testing.T) {
		got := value[statusData](t, replyData(t, call(t, "status", string(taskID))))
		a := got.Watchdog.Observation.Activity
		if got.ID != taskID || got.State != "running" || got.Active.Run != runID || got.Active.Phase != ports.RunRunning ||
			got.Watchdog.State != "observing" || !got.Watchdog.Observation.Current || a == nil ||
			a.Run != runID || a.Attempt != 1 || a.State != "unknown" || a.Coverage != "partial" ||
			a.Basis != "activity_gap" || a.Next != "inspect_trace" || a.Recent == nil || a.Recent.Event != 12 ||
			!a.Recent.At.Equal(started) || a.Recent.Fact.Sequence != 126 || a.Recent.Fact.Phase != "completed" ||
			a.Recent.Fact.Transport != ports.WorkerBatch || a.Recent.Fact.Tool != "command" {
			t.Fatalf("status binding or worker activity lost: %+v, activity=%+v", got, a)
		}
	})
	t.Run("overview", func(t *testing.T) {
		out := call(t, "status", string(taskID), "--overview")
		if want := "Task " + string(taskID) + "  running [running]\n"; string(out) != want {
			t.Fatalf("overview = %q, want %q", out, want)
		}
	})
	t.Run("task-surface", func(t *testing.T) {
		wire := replyData(t, call(t, "task-surface", string(taskID)))
		got := value[presentation.TaskSurface](t, wire).Task
		if got.ID != taskID || got.Kind != ports.StandaloneTask || got.Status != "running" ||
			got.Run == nil || *got.Run != runID || got.Progress == nil ||
			got.Progress.State != "observed" || got.Progress.Stage != "implement" || got.Progress.Attempt != 1 {
			t.Fatalf("task surface binding or activity progress lost: %s", wire)
		}
	})
}
