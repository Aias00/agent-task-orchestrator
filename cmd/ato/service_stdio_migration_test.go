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
	for _, tc := range []struct {
		name string
		args []string
		want ports.ErrorCode
	}{
		{"local", []string{"mcp", "--stdio"}, ports.ErrUsage},
		{"cluster", []string{"cluster", "mcp", "--stdio"}, ports.ErrUsage},
		{"missing-config-file", []string{"mcp", "--stdio", "--config", "missing.json"}, ports.ErrInvalidServerConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, append([]string{"--ato-cli-fixture"}, tc.args...)...)
			cmd.Dir = root
			cmd.Env = []string{"HOME=" + root, "ATO_HOME=" + filepath.Join(root, "ato"),
				"CODEX_HOME=" + filepath.Join(root, "codex")}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != envelope.ExitCode(tc.want) || len(stdout) != 0 {
				t.Fatalf("ato %q: exit %v, stdout %q, stderr %q", tc.args, err, stdout, &stderr)
			}
			var result envelope.Result
			if err := json.Unmarshal(stderr.Bytes(), &result); err != nil || result.OK || result.Error == nil || result.Error.Code != tc.want {
				t.Fatalf("expected %s on stderr: %q (%v)", tc.want, &stderr, err)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid command changed the fixture: %v (%v)", entries, err)
			}
		})
	}
}
