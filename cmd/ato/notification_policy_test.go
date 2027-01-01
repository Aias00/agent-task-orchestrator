package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestTaskFailureMuteCLI(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	ctx := t.Context()
	layout := host.LayoutFromEnv()
	requireNoError(t, sqlite.InitializeLocal(ctx, layout.TasksDB))
	requireNoError(t, sqlite.InitializeRequests(ctx, layout.RequestsDB))
	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, contract.Codec{}, "fixture", false)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, store.Close()) })
	repo := ports.Repository{Root: filepath.Join(root, "repo"), Key: "fixture-repo"}
	const a ports.TaskID = "task-00000000000000000000000000000001"
	const b ports.TaskID = "task-00000000000000000000000000000002"
	doc := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	for _, id := range []ports.TaskID{a, b} {
		_, err := store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
			Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: repo}},
			Spec:    ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: "0000000000000000000000000000000000000001"},
		}})
		requireNoError(t, err)
	}
	exe, err := os.Executable()
	requireNoError(t, err)
	f := runtimeCLI{root: root, bin: exe, store: store}
	cli := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, append([]string{"--ato-cli-fixture", "system", "notification-policy"}, args...)...)
		cmd.Dir = root
		return cmd
	}
	assertPolicy := func(id ports.TaskID, wantMuted bool, wantReason any, flags ...string) {
		t.Helper()
		args := append([]string{"system", "notification-policy", "--task-id", string(id)}, flags...)
		data := value[map[string]any](t, f.call(t, args...))
		if data["task_id"] != string(id) || data["repo"] != repo.Root || data["task_failure_muted"] != wantMuted ||
			data["task_failure_mute_reason"] != wantReason {
			t.Fatalf("policy for %s: %v", id, data)
		}
	}
	defaultPolicy := f.call(t, "system", "notification-policy")
	defaultView := value[map[string]any](t, defaultPolicy)
	if defaultView["notification_mode"] != "normal" || defaultView["notification_mode_source"] != "legacy_default" ||
		defaultView["progress_notifications_enabled"] != true {
		t.Fatalf("default policy: %v", defaultView)
	}
	assertPolicy(a, false, nil)
	assertPolicy(a, true, "TASK_FAILURE_MUTED", "--mute-failures")
	assertPolicy(a, true, "TASK_FAILURE_MUTED", "--mute-failures")
	assertPolicy(a, true, "TASK_FAILURE_MUTED")
	assertPolicy(b, false, nil)
	events, err := store.Events(ctx, a, nil, 20)
	requireNoError(t, err)
	if len(events) != 1 || events[0].Kind != "task_failure_notifications_muted" {
		t.Fatalf("repeated setter or read created events: %+v", events)
	}
	if after := f.call(t, "system", "notification-policy"); !bytes.Equal(after, defaultPolicy) {
		t.Fatalf("default policy changed: %s -> %s", defaultPolicy, after)
	}

	settings := filepath.Join(layout.StateRoot, "settings.json")
	requireNoError(t, os.WriteFile(settings, []byte(`{"notification_mode":"verbose"}`), 0600))
	verbose := value[map[string]any](t, f.call(t, "system", "notification-policy"))
	if verbose["notification_mode"] != "verbose" || verbose["notification_mode_source"] != "settings" || verbose["progress_notifications_enabled"] != true {
		t.Fatalf("verbose policy: %v", verbose)
	}
	cfg, err := json.Marshal(map[string]any{"notification_mode": "quiet", "muted_repos": []string{repo.Root}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(settings, cfg, 0600))
	assertPolicy(a, false, "REPOSITORY_MUTED", "--unmute-failures")
	assertPolicy(a, false, "REPOSITORY_MUTED", "--unmute-failures")
	assertPolicy(b, false, "REPOSITORY_MUTED")
	quiet := value[map[string]any](t, f.call(t, "system", "notification-policy", "--task-id", string(a)))
	if quiet["notification_mode"] != "quiet" || quiet["notification_mode_source"] != "settings" || quiet["progress_notifications_enabled"] != false {
		t.Fatalf("quiet task policy: %v", quiet)
	}
	requireNoError(t, os.WriteFile(settings, []byte(`{"notifications_enabled":false}`), 0600))
	assertPolicy(a, false, "NOTIFICATIONS_DISABLED")

	// The independent CLI writers must retain both tasks' settings.
	first, second := cli("--task-id", string(a), "--mute-failures"), cli("--task-id", string(b), "--mute-failures")
	requireNoError(t, first.Start())
	requireNoError(t, second.Start())
	requireNoError(t, first.Wait())
	requireNoError(t, second.Wait())
	assertPolicy(a, true, "NOTIFICATIONS_DISABLED")
	assertPolicy(b, true, "NOTIFICATIONS_DISABLED")

	for _, tc := range []struct {
		args []string
		code ports.ErrorCode
	}{
		{[]string{"--mute-failures"}, ports.ErrUsage},
		{[]string{"--task-id", string(a), "--mute-failures", "--unmute-failures"}, ports.ErrUsage},
		{[]string{"--task-id", "task-0000"}, ports.ErrInvalidID},
		{[]string{"--task-id="}, ports.ErrInvalidID},
		{[]string{"--task-id", "task-00000000000000000000000000000003", "--mute-failures"}, ports.ErrNotFound},
	} {
		raw, err := cli(tc.args...).Output()
		result := value[envelope.Result](t, raw)
		if err == nil || result.OK || result.Error == nil || result.Error.Code != tc.code {
			t.Fatalf("policy %v: exit %v, reply %s, want %s", tc.args, err, raw, tc.code)
		}
	}
}
