package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

const observerFixtureHome = "observer-fixture-ato"

func TestObserverDaemonStartStatusStop(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	t.Setenv("HOME", root)
	t.Setenv("ATO_HOME", filepath.Join(root, observerFixtureHome))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	for _, key := range []string{"ATO_REPO_ROOT", "ATO_REPO_ALIAS", "ATO_REPO_KEY", "ATO_ACTOR_FILE"} {
		t.Setenv(key, "")
	}
	exe, err := os.Executable()
	requireNoError(t, err)
	t.Setenv("ATO_QUEUE_BIN", exe)
	layout := host.LayoutFromEnv()
	_, err = host.Maintenance(t.Context(), layout, "initialize", "local")
	requireNoError(t, err)
	cmd := func(ctx context.Context, action string) (ports.ObserverReport, error) {
		c := exec.CommandContext(ctx, exe, "--ato-cli-fixture", "system", action)
		c.Dir = root
		data, runErr := c.Output()
		var reply envelope.Result
		if err := json.Unmarshal(data, &reply); err != nil {
			return ports.ObserverReport{}, fmt.Errorf("observer %s exit %v, invalid JSON %q: %w", action, runErr, data, err)
		}
		if !reply.OK {
			return ports.ObserverReport{}, reply.Error
		}
		var report ports.ObserverReport
		err := json.Unmarshal(reply.Data, &report)
		return report, err
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		_, err := cmd(ctx, "observer-stop")
		requireNoError(t, err)
	})
	started, err := cmd(t.Context(), "observer-start")
	requireNoError(t, err)
	if !started.Current || started.Process == nil || started.Process.PID <= 1 || started.Process.Birth == "" || started.StartedAt == nil || started.Heartbeat == nil {
		t.Fatalf("daemon didn't publish current identity: %+v", started)
	}
	current, err := cmd(t.Context(), "observer-status")
	requireNoError(t, err)
	if !current.Current || current.Process == nil || *current.Process != *started.Process || current.StartedAt == nil || !current.StartedAt.Equal(*started.StartedAt) {
		t.Fatalf("status lost daemon identity: %+v", current)
	}
	stopped, err := cmd(t.Context(), "observer-stop")
	requireNoError(t, err)
	if stopped.Current || stopped.Process != nil {
		t.Fatalf("observer still publishing after stop: %+v", stopped)
	}
	// A synthetic target without a Codex session proves repo muting happens
	// before the queue or the target verifier can run.
	store, err := sqlite.OpenLocal(t.Context(), layout.TasksDB, contract.Codec{}, "observer-fixture", false)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, store.Close()) })
	repo := ports.Repository{Root: filepath.Join(root, "repository"), Key: ports.RepoKey(filepath.Join(root, "repository", ".git"))}
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.StandaloneTask, Repository: repo}
	target := "12345678-1234-4234-9234-123456789abc"
	spec := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	_, err = store.CreateTask(t.Context(), ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: task}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target},
		Spec: ports.FrozenSpec{Document: spec, Digest: contract.SHA256(spec), Base: "0000000000000000000000000000000000000001"},
	}})
	requireNoError(t, err)
	requireNoError(t, store.Enqueue(t.Context(), ports.Notification{TaskID: task.ID, Kind: ports.NoticeWatchdog,
		DedupeKey: "watchdog:muted-fixture", Target: &target, Body: "synthetic notice"}))
	settings, err := json.Marshal(map[string]any{"notifications_enabled": true, "muted_repos": []string{repo.Root}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), settings, 0600))
	restarted, err := cmd(t.Context(), "observer-start")
	requireNoError(t, err)
	if !restarted.Current || restarted.StartedAt == nil || !restarted.StartedAt.After(*started.StartedAt) || restarted.Process == nil || *restarted.Process == *started.Process {
		t.Fatalf("observer did not publish a new instance: %+v", restarted)
	}
	wait, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		rows, err := store.NoticeHistory(wait, task.ID)
		requireNoError(t, err)
		if len(rows) == 1 && rows[0].State == ports.NoticeMuted {
			if rows[0].ReceiptID != nil || rows[0].Reason == nil || *rows[0].Reason != "REPOSITORY_MUTED" {
				t.Fatalf("unexpected muted receipt state: %+v", rows[0])
			}
			break
		}
		if len(rows) != 1 || rows[0].State != ports.NoticePending && rows[0].State != ports.NoticeClaimed {
			t.Fatalf("muted watchdog crossed the policy gate: %+v", rows)
		}
		select {
		case <-wait.Done():
			t.Fatal("observer did not apply the repository mute")
		case <-tick.C:
		}
	}
}
