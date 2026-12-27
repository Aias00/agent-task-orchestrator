package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

func TestClusterWritableRootMayBeAMount(t *testing.T) {
	root := "/fixture/mount"
	mount := "14 13 0:42 / " + root + " rw - tmpfs tmpfs rw\n"
	sibling := "16 13 0:44 / " + root + "-sibling rw - tmpfs tmpfs rw\n"
	if err := checkWritableMounts(mount+sibling, []string{root}); err != nil {
		t.Fatal(err)
	}
	nested := "15 14 0:43 / " + root + `/nested\040one rw - tmpfs tmpfs rw`
	if err := checkWritableMounts(mount+nested, []string{root}); err == nil || !strings.Contains(err.Error(), "nested mount") {
		t.Fatalf("nested mount returned %v", err)
	}
}

func TestClusterNativePathsRejectProtectedRootsBeforeSandboxSetup(t *testing.T) {
	base := "/tmp"
	if runtime.GOOS == "darwin" {
		base = "/private/tmp"
	}
	root, err := os.MkdirTemp(base, "ato-native-fixture-")
	t.Cleanup(func() { os.RemoveAll(root) })
	if err != nil {
		t.Fatal(err)
	}
	work, run, home, metadata := filepath.Join(root, "work"), filepath.Join(root, "run"), filepath.Join(root, "home"), filepath.Join(root, "gitdir")
	ato, codex := filepath.Join(root, "state", "v2"), filepath.Join(root, "codex")
	for _, dir := range []string{work, run, home, metadata, ato, codex} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: ../gitdir\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dirs, _, err := gitMetadata(work)
	if err != nil || len(dirs) != 1 || dirs[0] != metadata {
		t.Fatalf("git metadata = %v, %v", dirs, err)
	}
	protected := append([]string{work, run, ato, codex}, dirs...)
	req := ports.SandboxRequest{Role: ports.ProcessWorker, Provider: ports.ProviderPi, Worktree: work, RuntimeDir: run}
	for _, path := range []string{filepath.Join(work, "child"), run, metadata, filepath.Join(home, ".cursor"), filepath.Join(ato, "child"), codex} {
		s := Sandboxes{PiState: path}
		if paths, err := s.nativePaths(req, home, protected); err == nil || len(paths) != 0 {
			t.Fatalf("accepted native path %s: %v, %v", path, paths, err)
		}
	}
	if paths, err := (Sandboxes{PiState: filepath.Join(home, ".pi", "agent")}).nativePaths(req, home, protected); err != nil || len(paths) != 1 {
		t.Fatalf("dedicated native path under %s = %v, %v", home, paths, err)
	}
}

func TestClusterClaudeTemporaryDirectoryRequiresOwnerAndNoSymlink(t *testing.T) {
	root := t.TempDir()
	owned := filepath.Join(root, "owned")
	if err := os.Mkdir(owned, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "claude-synthetic")
	if err := os.Symlink(owned, path); err != nil {
		t.Fatal(err)
	}
	if err := ownedDirectory(path); err == nil {
		t.Fatal("owned directory alias was accepted")
	}
	if err := ownedDirectoryBy(owned, os.Getuid()+1); err == nil {
		t.Fatal("directory passed for the wrong owner")
	}
	if err := ownedDirectory(owned); err != nil {
		t.Fatal(err)
	}
}

func TestClusterArgumentLimitLeavesNoProcess(t *testing.T) {
	started := false
	result, err := (Executor{}).Run(t.Context(), ports.ExecRequest{
		Role: ports.ProcessReviewer, Directory: t.TempDir(), NewSession: true,
		Argv: []string{"/bin/sh", "-c", "exit 0", "fixture", strings.Repeat("x", 4<<20)}, Env: []string{},
	}, ports.ExecHooks{Started: func(ports.ProcessGroup) error {
		started = true
		return nil
	}})
	if !errors.Is(err, unix.E2BIG) || started || result.Cleanup != ports.ProcessAbsent {
		t.Fatalf("argument limit left an ambiguous process: cleanup=%s started=%t error=%v", result.Cleanup, started, err)
	}
}
