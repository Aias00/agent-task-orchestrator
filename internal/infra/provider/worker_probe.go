package provider

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var (
	cursorBanner     = regexp.MustCompile(`(?im)^[ \t]*start the cursor agent[ \t\r]*$`)
	otherAgentBanner = regexp.MustCompile(`(?im)^[ \t]*(?:grok build tui|usage:[ \t]+(?:grok|codex|claude|pi)(?:[ \t].*)?)[ \t\r]*$`)
)

func (a Adapter) cursorPreflight(ctx context.Context, exe string) (ports.ErrorCode, string, string) {
	help, code := a.probeWorkerHelp(ctx, exe, ports.ProviderCursor, []string{"--help"})
	if code != ok {
		return code, probeReason(code), probeReasonCode(code)
	}
	if otherAgentBanner.MatchString(help) {
		return ports.ErrProviderExecutableMismatch, "help identifies a different provider", "identity_mismatch"
	}
	if !cursorBanner.MatchString(help) {
		return ports.ErrProviderProbeFailed, "help is missing the Cursor identity banner", "identity_mismatch"
	}
	if option := missingHelpOption(help, []string{"--print", "--output-format", "stream-json", "--workspace", "--sandbox", "--mode", "--trust", "--force"}); option != "" {
		return ports.ErrProviderProbeFailed, "help is missing " + option, "protocol_mismatch"
	}
	return ok, "", "identity_and_protocol_match"
}

func missingHelpOption(help string, required []string) string {
	for _, option := range required {
		token := regexp.MustCompile(`(?:^|[^\w-])` + regexp.QuoteMeta(option) + `(?:$|[^\w-])`)
		if !token.MatchString(help) {
			return option
		}
	}
	return ""
}

func probeReason(code ports.ErrorCode) string {
	switch code {
	case ports.ErrProviderProbeTimeout:
		return "help probe timed out"
	case ports.ErrCleanupBlocked:
		return "help probe cleanup could not be verified"
	case ports.ErrStopped:
		return "help probe stopped"
	default:
		return "help probe failed or exceeded its output limit"
	}
}

func probeReasonCode(code ports.ErrorCode) string {
	switch code {
	case ports.ErrProviderProbeTimeout:
		return "probe_timeout"
	case ports.ErrCleanupBlocked:
		return "cleanup_blocked"
	case ports.ErrStopped:
		return "probe_stopped"
	default:
		return "probe_failed"
	}
}

func (a Adapter) probeWorkerHelp(ctx context.Context, exe string, kind ports.ProviderKind, args []string) (string, ports.ErrorCode) {
	stdout, stderr, code := a.probeExecutable(ctx, exe, kind, args, 32<<10)
	return string(stdout) + "\n" + string(stderr), code
}

func (a Adapter) probeExecutable(ctx context.Context, exe string, kind ports.ProviderKind, args []string, limit int64) ([]byte, []byte, ports.ErrorCode) {
	if a.Exec == nil {
		return nil, nil, ports.ErrProviderProbeFailed
	}
	dir, err := os.MkdirTemp("", "ato-worker-probe-")
	if err != nil {
		return nil, nil, ports.ErrProviderProbeFailed
	}
	defer os.RemoveAll(dir)
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	env := Environment(a.environment(), a.Config.TransportCredentialNames, a.secrets())
	env = setEnvironment(env, map[string]string{"TMPDIR": dir})
	if a.Config.isolateWorkerProbe {
		env = []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=/usr/bin:/bin"}
	}
	switch kind {
	case ports.ProviderCodex:
		env = setEnvironment(env, map[string]string{"CODEX_HOME": dir})
	case ports.ProviderClaude:
		env = setEnvironment(env, map[string]string{"CLAUDE_CONFIG_DIR": dir})
	case ports.ProviderPi:
		env = setEnvironment(env, map[string]string{
			"PI_CODING_AGENT_DIR": dir, "PI_OFFLINE": "1", "PI_TELEMETRY": "0",
		})
	}
	cmd := command(ports.ProcessProbe, dir, env, append([]string{exe}, args...), "")
	cmd.MaxOutputBytes = limit
	result, err := a.Exec.Run(short, cmd, ports.ExecHooks{})
	code := executionCode(result, err)
	switch {
	case code == ports.ErrStopped || code == ports.ErrCleanupBlocked:
		return nil, nil, code
	case errors.Is(short.Err(), context.DeadlineExceeded) || code == processTimeout:
		return nil, nil, ports.ErrProviderProbeTimeout
	case result.Truncated || short.Err() != nil || int64(len(result.Stdout))+int64(len(result.Stderr)) > limit:
		return nil, nil, ports.ErrProviderProbeFailed
	default:
		if code != ok {
			return result.Stdout, result.Stderr, ports.ErrProviderProbeFailed
		}
		return result.Stdout, result.Stderr, ok
	}
}

func (a Adapter) workerPreflight(ctx context.Context, exe string, kind ports.ProviderKind, transport ports.WorkerTransport) (ports.ErrorCode, string, string) {
	if kind == ports.ProviderCursor {
		return a.cursorPreflight(ctx, exe)
	}
	args := []string{"--help"}
	var banner *regexp.Regexp
	var required []string
	switch kind {
	case ports.ProviderCodex:
		args, banner = []string{"exec", "--help"}, codexExecBanner
		required = []string{"--sandbox", "--json", "--output-schema", "--output-last-message"}
		if transport == ports.WorkerAppServer {
			args, banner = []string{"app-server", "--help"}, codexAppServerBanner
			required = []string{"--listen", "stdio://"}
		}
	case ports.ProviderClaude:
		banner = claudeBanner
		required = []string{"--print", "--output-format", "stream-json", "--json-schema", "--safe-mode", "--restricted",
			"--no-session-persistence", "--disable-slash-commands", "--verbose", "--permission-mode", "--tools",
			"--allowedTools", "--strict-mcp-config", "--mcp-config", "--session-id"}
	case ports.ProviderPi:
		args = []string{"--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-mcp",
			"--no-context-files", "--no-approve", "--offline", "--help"}
		banner = piBanner
		required = append(slices.Clone(args[:len(args)-1]), "--print", "--mode", "json", "--tools", "--extension", "--session")
	default:
		return ports.ErrUnsupportedCapability, "unsupported worker provider", "protocol_mismatch"
	}
	help, code := a.probeWorkerHelp(ctx, exe, kind, args)
	if code != ok {
		return code, probeReason(code), probeReasonCode(code)
	}
	if !banner.MatchString(help) {
		for _, identity := range workerHelpIdentities {
			if identity.kind != kind && identity.pattern.MatchString(help) {
				return ports.ErrProviderExecutableMismatch, "expected " + string(kind) + " CLI identity", "identity_mismatch"
			}
		}
		return ports.ErrProviderProbeFailed, "help is missing the expected " + string(kind) + " CLI banner", "protocol_mismatch"
	}
	if option := missingHelpOption(help, required); option != "" {
		return ports.ErrProviderProbeFailed, "help is missing " + option, "protocol_mismatch"
	}
	return ok, "", "identity_and_protocol_match"
}

var (
	codexExecBanner      = regexp.MustCompile(`(?im)^Usage:[ \t]+codex exec(?:[ \t]|$)`)
	codexAppServerBanner = regexp.MustCompile(`(?im)^Usage:[ \t]+codex app-server(?:[ \t]|$)`)
	claudeBanner         = regexp.MustCompile(`(?im)^Claude Code - starts an interactive session\b`)
	piBanner             = regexp.MustCompile(`(?im)^[ \t]*(?:Usage:[ \t]+)?pi[ \t]+\[options\]`)
)

var workerHelpIdentities = []struct {
	kind    ports.ProviderKind
	pattern *regexp.Regexp
}{
	{ports.ProviderCodex, regexp.MustCompile(`(?im)^Usage:[ 	]+codex(?:[ 	]|$)`)},
	{ports.ProviderClaude, claudeBanner},
	{ports.ProviderCursor, cursorBanner},
	{ports.ProviderPi, piBanner},
	{"grok", regexp.MustCompile(`(?im)^[ 	]*(?:Grok Build TUI|Usage:[ 	]+grok(?:[ 	]|$))`)},
}

// Inventory can measure an incompatible CLI after an identity-only help
// probe. Use an isolated profile for this additional probe.
func (a Adapter) rejectedWorkerVersion(ctx context.Context, exe string, kind ports.ProviderKind, transport ports.WorkerTransport, row *ports.WorkerDiagnostic) string {
	a.Config.isolateWorkerProbe = true
	args := []string{"--help"}
	banner := map[ports.ProviderKind]*regexp.Regexp{
		ports.ProviderClaude: claudeBanner, ports.ProviderPi: piBanner, ports.ProviderCursor: cursorBanner,
	}[kind]
	if kind == ports.ProviderCodex {
		args, banner = []string{"exec", "--help"}, codexExecBanner
		if transport == ports.WorkerAppServer {
			args, banner = []string{"app-server", "--help"}, codexAppServerBanner
		}
	}
	help, code := a.probeWorkerHelp(ctx, exe, kind, args)
	if code != ok || banner == nil || !banner.MatchString(help) || kind == ports.ProviderCursor && otherAgentBanner.MatchString(help) {
		return ""
	}
	if row.SelectionReason == "probe_failed" && kind == ports.ProviderPi {
		row.SelectionReason = "protocol_mismatch"
	}
	version, state := a.measuredWorkerVersion(ctx, exe, kind)
	row.VersionProbe = state
	return version
}

func (a Adapter) measuredWorkerVersion(ctx context.Context, exe string, kind ports.ProviderKind) (string, string) {
	stdout, stderr, code := a.probeExecutable(ctx, exe, kind, []string{"--version"}, 4096)
	if code != ok {
		return "", workerVersionFailure(kind, stderr)
	}
	version := workerVersionOutput(stdout, kind, a.secrets())
	if version == "" {
		return "", "unknown"
	}
	return version, "measured"
}

func workerVersionFailure(kind ports.ProviderKind, stderr []byte) string {
	line := strings.TrimSpace(string(stderr))
	if kind == ports.ProviderCursor && workerKeychainLine.MatchString(line) {
		return "keychain_locked"
	}
	if authLine.MatchString(line) {
		return "login_required"
	}
	switch strings.TrimSuffix(strings.ToLower(line), ".") {
	case "quota exhausted", "rate limit exceeded", "too many requests":
		return "quota_limited"
	}
	return "unknown"
}

var workerKeychainLine = regexp.MustCompile(`(?i)^(?:error:\s*)?(?:keychain is locked|keychain locked|user interaction is not allowed)(?:[.!])?$`)

func workerVersionOutput(stdout []byte, kind ports.ProviderKind, secrets []string) string {
	raw := strings.TrimSpace(string(stdout))
	if len(raw) > 512 || strings.ContainsFunc(raw, unicode.IsControl) || containsSecret([]byte(raw), secrets) {
		return ""
	}
	fields := strings.Fields(raw)
	if len(fields) == 2 {
		if expected := workerVersionNames[kind]; !slices.Contains(expected, fields[0]) {
			return ""
		}
	}
	if len(fields) == 3 && kind != ports.ProviderClaude {
		return ""
	}
	return contract.ReportedWorkerVersion(&raw)
}

var workerVersionNames = map[ports.ProviderKind][]string{
	ports.ProviderCodex: {"codex", "codex-cli"}, ports.ProviderClaude: {"claude"},
	ports.ProviderCursor: {"cursor-agent"}, ports.ProviderPi: {"pi"},
}
