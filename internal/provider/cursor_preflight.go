package provider

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

var (
	cursorBanner       = regexp.MustCompile(`(?im)^[ \t]*start the cursor agent[ \t\r]*$`)
	otherAgentBanner   = regexp.MustCompile(`(?im)^[ \t]*(?:grok build tui|usage:[ \t]+(?:grok|codex|claude|pi)(?:[ \t].*)?)[ \t\r]*$`)
	safeExecutableName = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)
)

func (a Adapter) cursorPreflight(ctx context.Context, exe string) (ports.ErrorCode, string) {
	const correction = " Correct PATH or set ATO_CURSOR_BIN to the Cursor CLI."
	if exe == "" {
		return noExecutable, "Cursor CLI executable is unavailable." + correction
	}
	executable := "the resolved executable"
	if base := filepath.Base(exe); safeExecutableName.MatchString(base) && !containsSecret([]byte(base), a.secrets()) {
		executable = "the resolved executable (" + base + ")"
	}
	failed := "Could not verify Cursor CLI batch support for " + executable + "." + correction
	if a.Exec == nil {
		return ports.ErrProviderProbeFailed, failed
	}
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	env := Environment(a.environment(), a.Config.TransportCredentialNames, a.secrets())
	cmd := command(ports.ProcessProbe, filepath.Dir(exe), env, []string{exe, "--help"}, "")
	cmd.MaxOutputBytes = 16 << 10
	result, err := a.Exec.Run(short, cmd, ports.ExecHooks{})
	code := executionCode(result, err)
	if errors.Is(short.Err(), context.DeadlineExceeded) || code == processTimeout {
		return ports.ErrProviderProbeTimeout, "Cursor CLI help probe timed out for " + executable + "." + correction
	}
	if code == noExecutable {
		return noExecutable, "Cursor CLI executable is unavailable." + correction
	}
	if code != ok || result.Truncated || short.Err() != nil {
		return ports.ErrProviderProbeFailed, failed
	}

	help := string(result.Stdout) + "\n" + string(result.Stderr)
	if otherAgentBanner.MatchString(help) {
		return ports.ErrProviderExecutableMismatch, "Expected the Cursor CLI, but " + executable + " identifies a different provider." + correction
	}
	if !cursorBanner.MatchString(help) || !strings.Contains(help, "--print") ||
		!strings.Contains(help, "--output-format") || !strings.Contains(help, "stream-json") ||
		!strings.Contains(help, "--workspace") || !strings.Contains(help, "--sandbox") ||
		!strings.Contains(help, "--mode") || !strings.Contains(help, "--trust") || !strings.Contains(help, "--force") {
		return ports.ErrProviderProbeFailed, failed
	}
	return ok, ""
}
