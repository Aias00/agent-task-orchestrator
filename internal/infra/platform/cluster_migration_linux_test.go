//go:build linux

package platform

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

type clusterArgumentLimitExecutor struct{ ports.Exec }

func (clusterArgumentLimitExecutor) Run(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
	return ports.ProcessResult{Cleanup: ports.ProcessAbsent}, unix.E2BIG
}

func TestClusterLinuxSandboxTranslatesAliasesAndRemovesLaunchFiles(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, run, home, gitdir := filepath.Join(root, "work + [fixture]"), filepath.Join(root, "run"), filepath.Join(root, "home"), filepath.Join(root, "gitdir")
	for _, dir := range []string{work, run, home, gitdir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, ".git"), []byte("gitdir: ../gitdir\n"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	aliasWork, aliasRun := filepath.Join(alias, filepath.Base(work)), filepath.Join(alias, "run")
	network := true
	req := ports.SandboxRequest{Provider: ports.ProviderPi, Role: ports.ProcessWorker, Worktree: aliasWork, RuntimeDir: aliasRun,
		Policy: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite, NetworkAccess: &network}}
	meta, relative, err := gitMetadata(work)
	if err != nil {
		t.Fatal(err)
	}
	cmd := ports.ExecRequest{Role: req.Role, Argv: []string{"/bin/true", "--session", filepath.Join(aliasRun, "session.jsonl")},
		Env: []string{"TMPDIR=" + filepath.Join(aliasRun, "tmp"), "CTASK_AGENT_REPO=" + aliasWork, "JITI_CACHE=" + filepath.Join(aliasRun, "jiti")}}
	prepared, err := prepareLinux(req, cmd, work, run, home, meta, relative, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(prepared.Argv[len(prepared.Argv)-2:], []string{"--session", mountRuntime + "/session.jsonl"}) {
		t.Fatalf("session was not translated: %v", prepared.Argv)
	}
	for key, expected := range map[string]string{"TMPDIR": mountRuntime + "/tmp", "JITI_CACHE": mountRuntime + "/jiti", "CTASK_AGENT_REPO": mountWorktree} {
		if value := EnvValue(prepared.Env, key); value != expected {
			t.Errorf("%s = %s, expected %s", key, value, expected)
		}
	}
	joined := "\x00" + strings.Join(prepared.Argv, "\x00") + "\x00"
	if !strings.Contains(joined, "\x00--tmpfs\x00/tmp\x00") || strings.Contains(joined, "\x00--remount-ro\x00/proc\x00") {
		t.Fatal("wrapper mount flags changed")
	}
	scratch, err := filepath.Glob(filepath.Join(run, "sandbox-data-*"))
	if err != nil || len(scratch) != 1 {
		t.Fatalf("scratch directories %v: %v", scratch, err)
	}
	data, err := os.ReadFile(filepath.Join(scratch[0], "git-pointer"))
	mapped := exposeTemp(make(map[string]string), gitdir)
	if err != nil || string(data) != "gitdir: "+mapped+"\n" {
		t.Fatalf("Git pointer = %q, %v", data, err)
	}
	s := Sandboxes{Exec: clusterArgumentLimitExecutor{}}
	_, launchErr := s.runPrepared(t.Context(), req, ports.SandboxedExec{Exec: prepared}, ports.ExecHooks{})
	if !errors.Is(launchErr, unix.E2BIG) {
		t.Fatalf("launch error changed: %v", launchErr)
	}
	if files, err := os.ReadDir(run); err != nil || len(files) != 0 {
		t.Fatalf("launch files survived: %v, %v", files, err)
	}
}
