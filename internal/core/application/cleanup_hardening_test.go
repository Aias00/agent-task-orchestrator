package application

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestCleanupGitIgnoresPathGlobalConfigAndCleanFilters(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitattributes", "file.txt")
	runGit("commit", "-q", "-m", "init")

	// Commit a larger fixture before poisoning filters/env so ReadOnlyGit output-cap test stays clean.
	big := make([]byte, 128*1024)
	for i := range big {
		big[i] = 'x'
	}
	if err := os.WriteFile(filepath.Join(repo, "big.bin"), big, 0600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "big.bin")
	runGit("commit", "-q", "-m", "big")

	// Configure a clean filter with absolute binaries so execution would succeed unless neutralized.
	filterMarker := filepath.Join(t.TempDir(), "filter-ran")
	runGit("config", "filter.evil.clean", "/usr/bin/touch "+filterMarker+" && /bin/cat")
	runGit("config", "filter.evil.required", "true")
	// Touch mtime so git status must re-hash file.txt through the clean filter unless neutralized.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(repo, "file.txt"), future, future); err != nil {
		t.Fatal(err)
	}

	// Put a decoy git earlier in PATH.
	fakeBin := t.TempDir()
	pathMarker := filepath.Join(t.TempDir(), "fake-git-ran")
	fakeGit := filepath.Join(fakeBin, "git")
	if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\n/usr/bin/touch "+pathMarker+"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin)

	// Point GIT_CONFIG_GLOBAL at a poisoned config.
	globalMarker := filepath.Join(t.TempDir(), "global-cfg-ran")
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[core]\n\tfsmonitor = /usr/bin/touch "+globalMarker+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	if err := cleanupClean(ctx, ports.Worktree{Path: repo}, nil); err != nil {
		t.Fatalf("cleanupClean failed on clean repo with neutralized filter: %v", err)
	}
	for name, marker := range map[string]string{
		"filter.evil.clean": filterMarker,
		"PATH git decoy":    pathMarker,
		"GIT_CONFIG_GLOBAL": globalMarker,
	} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("%s unexpectedly executed (%v)", name, err)
		}
	}

	// Verify gitops.ReadOnlyGit cancels quickly when stdout exceeds the configured limit.
	start := time.Now()
	if _, _, err := gitops.ReadOnlyGit(ctx, repo, false, 64, "show", "HEAD:big.bin"); err == nil {
		t.Fatal("expected output limit error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("ReadOnlyGit stalled on output overflow: %v", elapsed)
	}
}
