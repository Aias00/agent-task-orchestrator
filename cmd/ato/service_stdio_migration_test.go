package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestMCPStdioUsageBeforeBootstrap(t *testing.T) {
	exe, err := os.Executable()
	requireNoError(t, err)
	for _, args := range [][]string{{"mcp", "--stdio"}, {"cluster", "mcp", "--stdio"}} {
		t.Run(args[0], func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, append([]string{"--ato-cli-fixture"}, args...)...)
			cmd.Dir = root
			cmd.Env = []string{"HOME=" + root, "ATO_HOME=" + filepath.Join(root, "ato"),
				"CODEX_HOME=" + filepath.Join(root, "codex")}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 || len(stdout) != 0 {
				t.Fatalf("ato %q: exit %v, stdout %q, stderr %q", args, err, stdout, &stderr)
			}
			var result envelope.Result
			if err := json.Unmarshal(stderr.Bytes(), &result); err != nil || result.OK || result.Error == nil || result.Error.Code != ports.ErrUsage {
				t.Fatalf("expected USAGE on stderr: %q (%v)", &stderr, err)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid command changed the fixture: %v (%v)", entries, err)
			}
		})
	}
}
