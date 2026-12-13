package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestLocalWorktreeStorageCLI(t *testing.T) {
	// Each verified delivery lands on HEAD, so the next task must add a fresh change.
	f := newRuntimeCLI(t, fixtureFindOutput+`printf 'new product\n' >> delivered.txt
`+fixtureWorkerOK)
	layout := host.LayoutFromEnv()
	settingsPath := filepath.Join(layout.StateRoot, "settings.json")
	requireNoError(t, os.WriteFile(settingsPath, []byte(`{"notifications_enabled":false,"future_setting":{"keep":true}}`), 0600))
	config := func(args ...string) host.WorktreeStorageStatus {
		t.Helper()
		return value[host.WorktreeStorageStatus](t, f.call(t, append([]string{"system", "worktree-storage"}, args...)...))
	}
	args := f.spec(t, `{"objective":"Deliver a file","scope":"fixture","authorization":"local fixture only",
		"commit_on_completion":true,"acceptance":[{"id":"check","kind":"command","description":"fixture","checks":[["/usr/bin/true"]]}]}`, "")
	start := func(expected string) ports.TaskRecord {
		t.Helper()
		id := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
		var row ports.TaskRecord
		// Foreground can observe the verified outcome before the host settles Git.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			var err error
			row, err = f.store.Task(t.Context(), id)
			requireNoError(t, err)
			if row.Summary.State == "completed" {
				break
			}
			if row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrHostFinalizationPending {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if row.Summary.State != "completed" {
			f.logRuntimeState(t)
			requireRuntimeState(t, f, id, "completed", "")
		}
		if row.Worktree.Path != filepath.Join(expected, string(id)) || row.HostGit == nil || row.HostGit.State != ports.EffectApplied {
			t.Fatalf("worktree or host publication differed: %+v, %+v", row.Worktree, row.HostGit)
		}
		return row
	}
	fail := func(code ports.ErrorCode, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), f.bin, append([]string{"--ato-cli-fixture"}, args...)...)
		cmd.Dir = f.root
		raw, err := cmd.Output()
		reply := value[envelope.Result](t, raw)
		if err == nil || reply.Error == nil || reply.Error.Code != code {
			t.Fatalf("ato %q: %s (%v), want %s", args, raw, err, code)
		}
	}
	if got := config("get"); got.Configured || !got.Available || got.Worktrees != layout.WorktreesDir {
		t.Fatalf("default storage: %+v", got)
	}
	old := start(layout.WorktreesDir)
	missing := filepath.Join(f.root, "missing", "storage")
	fail(ports.ErrWorktreeStorageUnavailable, "system", "worktree-storage", "set", missing)
	if _, err := os.Stat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("set created a missing ancestor: %v", err)
	}
	fail(ports.ErrInvalidServerConfig, "system", "worktree-storage", "set", "relative")
	alias := filepath.Join(f.root, "storage-alias")
	requireNoError(t, os.Symlink(f.root, alias))
	fail(ports.ErrWorktreeStorageUnavailable, "system", "worktree-storage", "set", filepath.Join(alias, "wrong-place"))
	if _, err := os.Stat(filepath.Join(f.root, "wrong-place")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("set followed a symlink: %v", err)
	}
	external := filepath.Join(f.root, "external-storage")
	if got := config("set", external); !got.Configured || !got.Available || got.Root != external {
		t.Fatalf("configured storage: %+v", got)
	}
	placed := start(filepath.Join(external, "worktrees"))
	placedID := string(placed.Summary.Task.ID)
	oldID := string(old.Summary.Task.ID)
	if diff := f.call(t, "project", "diff", oldID, "--stat"); !strings.Contains(string(diff), "delivered.txt") {
		t.Fatalf("default task diff after switch: %s", diff)
	}
	retired := filepath.Join(f.root, "disconnected")
	requireNoError(t, os.Rename(external, retired))
	// Model a mountpoint shadow directory, including the expected subdirectories.
	requireNoError(t, os.MkdirAll(filepath.Join(external, "worktrees"), 0700))
	requireNoError(t, os.MkdirAll(filepath.Join(external, "worktree-archives"), 0700))
	if got := config("get"); got.Available || !got.Configured {
		t.Fatalf("offline filesystem appeared available: %+v", got)
	}
	prune := exec.CommandContext(t.Context(), "git", "-C", f.repo, "worktree", "prune", "--expire", "now")
	if out, err := prune.CombinedOutput(); err != nil {
		t.Fatalf("git worktree prune: %v: %s", err, out)
	}
	fail(ports.ErrWorktreeStorageUnavailable, append([]string{"run", "--foreground"}, args...)...)
	fail(ports.ErrWorktreeStorageUnavailable, "system", "worktree-storage", "set", external)
	archiveCLI(t, f, ports.ErrWorktreeStorageUnavailable, placedID, "--confirm")
	for _, dir := range []string{"worktrees", "worktree-archives"} {
		entries, err := os.ReadDir(filepath.Join(external, dir))
		requireNoError(t, err)
		if len(entries) != 0 {
			t.Fatalf("offline path was populated: %v", entries)
		}
	}
	if got := config("reset"); got.Configured || got.Worktrees != layout.WorktreesDir {
		t.Fatalf("reset storage: %+v", got)
	}
	start(layout.WorktreesDir)
	requireNoError(t, os.RemoveAll(external))
	requireNoError(t, os.Rename(retired, external))
	if diff := f.call(t, "project", "diff", placedID, "--stat"); !strings.Contains(string(diff), "delivered.txt") {
		t.Fatalf("custom task diff after reset: %s", diff)
	}
	archived := archiveCLI(t, f, "", placedID, "--confirm")
	if archived.Path != placed.Worktree.Path || filepath.Dir(archived.ArchivePath) != filepath.Join(external, "worktree-archives") {
		t.Fatalf("archived outside original storage: %+v", archived)
	}
	if restored := archiveCLI(t, f, "", placedID, "--restore", "--confirm"); restored.Path != placed.Worktree.Path || restored.ArchivePath != archived.ArchivePath {
		t.Fatalf("restore changed placement: %+v", restored)
	}
	services, err := host.Bootstrap(t.Context())
	requireNoError(t, err)
	facts, err := services.Queries.Git.InspectWorktrees(t.Context(), placed.Spec.Repo, nil)
	closeErr := services.Close()
	requireNoError(t, err)
	requireNoError(t, closeErr)
	if !slices.ContainsFunc(facts.Worktrees, func(fact gitops.WorktreeFact) bool {
		return fact.Name == placedID && fact.Locked && fact.StorageLock
	}) {
		t.Fatalf("storage lock lost on restore: %+v", facts.Worktrees)
	}
	f.call(t, "project", "cleanup", placedID, "--confirm")
	if _, err := os.Stat(placed.Worktree.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup retained the checkout: %v", err)
	}
	settings, err := os.ReadFile(settingsPath)
	requireNoError(t, err)
	var fields map[string]json.RawMessage
	requireNoError(t, json.Unmarshal(settings, &fields))
	if len(fields) != 2 || string(fields["notifications_enabled"]) != "false" || !value[map[string]bool](t, fields["future_setting"])["keep"] {
		t.Fatalf("settings changed outside storage: %s", settings)
	}
}
