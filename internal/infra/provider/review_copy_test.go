package provider

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

func TestReviewCopyIsPrivateAndAttemptScoped(t *testing.T) {
	req := ports.ReviewRequest{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}, SessionMode: "fresh_only",
		Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "format-0"), PromptCopy: true,
		Prompt: strings.Repeat("评审\n", 17000) + "last observation"}
	path := filepath.Join(req.RuntimeDir, "tmp", ports.ReviewPromptFile)
	a, _ := batchAdapter(t, ports.ProviderCodex, "", "", 0)
	calls := 0
	a.Exec = recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		calls++
		if path != filepath.Join(platform.EnvValue(cmd.Env, "TMPDIR"), ports.ReviewPromptFile) ||
			argValue(cmd.Argv, "--sandbox") != "read-only" || strings.Contains(strings.Join(cmd.Argv, " "), "last observation") {
			t.Fatal("incorrect review attachment location or sandbox")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0400 {
			t.Fatalf("expected a private read-only file: %v %v", info, err)
		}
		b, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(b, cmd.Stdin) || string(b) != req.Prompt {
			t.Fatal("copy differs from dispatch or stdin")
		}
		return ports.ProcessResult{Cleanup: ports.ProcessExited}, context.DeadlineExceeded
	}}
	if _, err := a.RunReview(t.Context(), req); err != nil || calls != 1 {
		t.Fatalf("timeout: %v, calls %d", err, calls)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("copy retained after timeout: %v", err)
	}
	if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunReview(t.Context(), req); !errors.Is(err, os.ErrExist) || calls != 1 {
		t.Fatalf("reused stale copy: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "existing" {
		t.Fatal("overwrote another file")
	}
}
