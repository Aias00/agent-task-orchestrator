package provider

import (
	"context"
	"path/filepath"
	"regexp"
	"runtime"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func workerExecHooks(req ports.WorkerRequest, launch ports.WorkerLaunchEnvironment) ports.ExecHooks {
	hooks := req.Hooks.Exec
	if req.Hooks.WorkerStarted != nil {
		launch.Sandbox = req.Sandbox.Mode
		hooks.Started = func(group ports.ProcessGroup) error {
			return req.Hooks.WorkerStarted(group, launch)
		}
	}
	return hooks
}

func workerWitness(ctx context.Context, req ports.WorkerRequest, child ports.ChildProcess, source, version string) error {
	if req.Hooks.WorkerWitness == nil {
		return nil
	}
	return req.Hooks.WorkerWitness(ctx, child.Group(), ports.WorkerEnvironmentWitness{
		Source: source, Sandbox: req.Sandbox.Mode, AgentVersion: version,
	})
}

func (a Adapter) codexLaunch(req ports.WorkerRequest, grant platform.SocketGrant) ([]string, ports.WorkerLaunchEnvironment) {
	configured := a.Config.CodexConfiguredMCP
	if configured == nil && a.Config.CodexHome != "" && (len(a.Config.CodexDisabledMCP) != 0 || req.Hooks.WorkerStarted != nil) {
		configured = codexMCPNames(filepath.Join(a.Config.CodexHome, "config.toml"))
	}
	disable := platform.CodexMCPArgs(a.Config.CodexDisabledMCP, configured)
	flags := append(disable, grant.Args...)
	launch := ports.WorkerLaunchEnvironment{
		Platform: runtime.GOOS, SandboxBackend: "codex_native",
		LocalSocketPolicy: "unsampled", BasicMemory: basicMemoryConfig(configured, disable),
	}
	if len(grant.Args) != 0 {
		launch.LocalSocketPolicy = "local_proxy_allowlist"
		launch.LocalSocketSource = "codex_launch_flags"
	}
	return flags, launch
}

// Only the conventional server names in the inspected config are visible to
// ATO. The override is launch configuration, with no MCP health observation.
func basicMemoryConfig(configured map[string]bool, disabled []string) string {
	if configured == nil {
		return "unknown"
	}
	found := false
	for _, name := range []string{"basic-memory", "basic_memory", "basicmemory"} {
		if !configured[name] {
			continue
		}
		found = true
		want := "mcp_servers." + name + ".enabled=false"
		overridden := false
		for i := 1; i < len(disabled); i += 2 {
			if disabled[i] == want {
				overridden = true
				break
			}
		}
		if !overridden {
			return "configured"
		}
	}
	if found {
		return "disabled_by_launch"
	}
	return "not_configured"
}

var codexVersionInUserAgent = regexp.MustCompile(`^(?:codex_cli_rs|codex-cli|codex)/([0-9]+\.[0-9]+\.[0-9]+(?:-(?:alpha|beta|rc)(?:\.[0-9]+)?)?)(?: |$)`)

func codexProtocolVersion(userAgent string, secrets []string) string {
	match := codexVersionInUserAgent.FindStringSubmatch(userAgent)
	if len(match) != 2 || len(match[1]) > 48 || containsSecret([]byte(match[1]), secrets) {
		return ""
	}
	return match[1]
}

func dshLaunch(prepared ports.SandboxedExec) ports.WorkerLaunchEnvironment {
	backend := prepared.Report.Declaration.Protocol
	switch backend {
	case "seatbelt", "bubblewrap-apparmor":
	default:
		backend = ""
	}
	osName := runtime.GOOS
	if backend == "seatbelt" {
		osName = "darwin"
	} else if backend == "bubblewrap-apparmor" {
		osName = "linux"
	}
	return ports.WorkerLaunchEnvironment{Platform: osName, SandboxBackend: backend,
		LocalSocketPolicy: "unsampled", BasicMemory: "not_applicable",
		AgentVersion: dshVersion, VersionSource: "dsh_installation_preflight"}
}
