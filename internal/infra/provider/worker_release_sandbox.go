package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (m *WorkerVersions) verifyPackageSandbox(ctx context.Context, kind ports.ProviderKind, pack, version string) string {
	if kind == ports.ProviderCodex {
		return m.verifyCodexHandshake(ctx, pack, version)
	}
	base, err := os.MkdirTemp("", "ato-worker-sandbox-")
	if err != nil {
		return "sandbox"
	}
	defer os.RemoveAll(base)
	work, run, home := filepath.Join(base, "work"), filepath.Join(base, "run"), filepath.Join(base, "home")
	for _, path := range []string{work, run, home} {
		if os.Mkdir(path, 0700) != nil {
			return "sandbox"
		}
	}
	a := m.Adapter
	if sandbox, ok := a.Sandbox.(platform.Sandboxes); ok {
		// Use the real Worker sandbox and a disposable native profile.
		sandbox.Home, sandbox.ATOState, sandbox.CodexHome = home, filepath.Join(base, "ato"), filepath.Join(home, ".codex")
		sandbox.PiState = filepath.Join(home, ".pi", "agent")
		a.Sandbox = sandbox
	}
	network := false
	for _, mode := range []ports.SandboxMode{ports.SandboxReadOnly, ports.SandboxWorkspaceWrite} {
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		req := ports.SandboxRequest{Role: ports.ProcessWorker, Provider: kind, Worktree: work, RuntimeDir: run, WorkerReleaseDir: pack,
			Policy: ports.SandboxPolicy{Mode: mode, NetworkAccess: &network}}
		env := []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TMPDIR=" + run,
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "PI_OFFLINE=1", "PI_TELEMETRY=0"}
		cmd := command(ports.ProcessWorker, work, env, []string{filepath.Join(pack, workerReleaseEntrypoint(kind)), "--version"}, "")
		cmd.MaxOutputBytes = 4096
		result, err := a.run(check, cmd, ports.ExecHooks{}, &req)
		cancel()
		if executionCode(result, err) != ok || result.Truncated {
			if fact := workerVersionFailure(kind, result.Stderr); !result.Truncated && fact != "unknown" {
				return fact
			}
			return "sandbox"
		}
		if workerVersionOutput(result.Stdout, kind, a.secrets()) != version {
			return "version"
		}
	}
	return ""
}

func (a Adapter) installedWorkerPackage(kind ports.ProviderKind, exe string) string {
	if a.Config.WorkerReleaseRoot == "" {
		return ""
	}
	root, err := filepath.EvalSymlinks(a.Config.WorkerReleaseRoot)
	if err != nil {
		return ""
	}
	pack := filepath.Dir(filepath.Dir(exe))
	digest, prefix := strings.CutPrefix(filepath.Base(pack), string(kind)+"-")
	if filepath.Dir(pack) == root && prefix && contract.ValidSHA(ports.SHA256(digest)) && exe == filepath.Join(pack, workerReleaseEntrypoint(kind)) {
		return pack
	}
	return ""
}

// Probe the native protocol without starting a thread or submitting a turn.
func (m *WorkerVersions) verifyCodexHandshake(ctx context.Context, pack, target string) string {
	base, err := os.MkdirTemp("", "ato-worker-app-server-")
	if err != nil {
		return "probe"
	}
	defer os.RemoveAll(base)
	ctx, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	a := m.Adapter
	exe := filepath.Join(pack, workerReleaseEntrypoint(ports.ProviderCodex))
	env := []string{"HOME=" + base, "CODEX_HOME=" + base, "TMPDIR=" + base, "PATH=/usr/bin:/bin"}
	cmd := command(ports.ProcessProbe, base, env, []string{exe, "app-server", "--listen", "stdio://"}, "")
	cmd.MaxOutputBytes = 32 << 10
	child, err := a.Exec.Start(ctx, cmd, ports.ExecHooks{})
	if err != nil {
		return "protocol"
	}
	wire := openStdio(ctx, child, 32<<10)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	s := appServer{wire: wire, secrets: a.secrets(), ticker: ticker}
	info, err := s.handshake(ctx)
	cleanup := wire.finish(ctx, a.Inspector)
	if err != nil || cleanup != nil {
		return "protocol"
	}
	if reported := codexProtocolVersion(field[string](info, "userAgent"), s.secrets); reported != "" && reported != target {
		return "version"
	}
	return ""
}
