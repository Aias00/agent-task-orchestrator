package integrationtests

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"golang.org/x/sys/unix"
)

func fixtureCodexBatchHelp() ports.ProcessResult {
	return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited,
		Stdout: []byte("Usage: codex exec [OPTIONS] --sandbox --json --output-schema --output-last-message")}
}

func TestC17ProviderPolicyAndPreExecFailure(t *testing.T) {
	t.Run("offline", func(t *testing.T) { testOfflineProvider(t, false) })
	t.Run("offline_with_local_sockets", func(t *testing.T) { testOfflineProvider(t, true) })
}

func testOfflineProvider(t *testing.T, localSockets bool) {
	root := isolated(t)
	work, run := filepath.Join(root, "work"), filepath.Join(root, "run")
	must(t, os.Mkdir(work, 0700))
	binary := filepath.Join(root, "synthetic-codex")
	must(t, os.WriteFile(binary, []byte("fixture, never executed"), 0700))
	var sockets []string
	if localSockets {
		sockets = []string{filepath.Join(root, "socket")}
	}
	managed := localSockets && goruntime.GOOS == "darwin"
	calls := 0
	executor := fixtureExec(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		if r.Role == ports.ProcessProbe {
			return fixtureCodexBatchHelp(), nil
		}
		calls++
		for _, v := range []string{binary, "--sandbox", "workspace-write", "mcp_servers.configured.enabled=false"} {
			if !slices.Contains(r.Argv, v) {
				t.Fatalf("provider missed policy %q: %q", v, r.Argv)
			}
		}
		var proxy string
		for _, v := range r.Argv {
			if strings.Contains(v, "mcp_servers.missing") || strings.Contains(v, "inject.name") {
				t.Fatalf("unexpected permission override: %q", v)
			}
			if strings.HasPrefix(v, "features.network_proxy=") {
				if proxy != "" || !managed {
					t.Fatalf("unexpected network proxy: %q", v)
				}
				proxy = v
			} else if strings.Contains(v, "local_binding") {
				t.Fatalf("unexpected local binding override: %q", v)
			}
		}
		if slices.Contains(r.Argv, "sandbox_workspace_write.network_access=false") == managed ||
			slices.Contains(r.Argv, "sandbox_workspace_write.network_access=true") != managed ||
			slices.Contains(r.Argv, "--strict-config") != managed {
			t.Fatalf("unexpected offline network configuration: %q", r.Argv)
		}
		if managed {
			// The opted-in macOS proxy permits local sockets but denies external destinations.
			for _, flag := range []string{
				"enabled=true", "allow_local_binding=true", "allow_upstream_proxy=false",
				`domains={"?*"="deny"}`, strconv.Quote(sockets[0]) + ` = "allow"`,
			} {
				if !strings.Contains(proxy, flag) {
					t.Fatalf("offline proxy missed %q: %q", flag, proxy)
				}
			}
		}
		if slices.ContainsFunc(r.Env, func(v string) bool { return strings.Contains(v, "fixture-secret") }) {
			t.Fatalf("credential reached provider: %q", r.Env)
		}
		if r.Role != ports.ProcessWorker || !strings.HasPrefix(r.Directory, root+string(os.PathSeparator)) {
			t.Fatalf("bad placement: %+v", r)
		}
		return ports.ProcessResult{}, unix.EAGAIN
	})
	a := provider.Adapter{Exec: executor, Config: provider.Config{
		Env:         []string{"TEST_RPC=fixture-secret", "ALIAS=fixture-secret", "CODEX_HOME=" + os.Getenv("CODEX_HOME")},
		Executables: map[ports.ProviderKind]string{ports.ProviderCodex: binary}, TransportCredentialNames: []string{"TEST_RPC"},
		CodexDisabledMCP: []string{"configured", "missing", "inject.name"}, CodexConfiguredMCP: map[string]bool{"configured": true, "inject.name": true},
		CodexLocalSockets: sockets,
	}}
	agent := ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerBatch}
	b := ports.RunBinding{Task: ports.TaskBinding{ID: taskOne}, RunID: runOne, Attempt: 1}
	prompt := "Synthetic concern"
	req := ports.WorkerRequest{Agent: agent, Worktree: work, RuntimeDir: run, Prompt: prompt,
		Sandbox:  ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite, NetworkAccess: pointer(false)},
		Dispatch: ports.DispatchIntent{Run: b, Worker: agent, Ref: ports.EventRef{TaskID: taskOne, RunID: pointer(runOne), ID: 1}, PromptSHA: contract.SHA256([]byte(prompt))}}
	forged := req
	forged.Prompt = "changed after dispatch"
	_, err := a.RunWorker(t.Context(), forged)
	requireCode(t, err, ports.ErrBindingChanged)
	result, err := a.RunWorker(t.Context(), req)
	must(t, err)
	if calls != 1 || result.Reported || result.ExitCode != nil || result.FailureCode == nil || *result.FailureCode != "EAGAIN" {
		t.Fatalf("spawn failure invented execution evidence: %+v calls=%d", result, calls)
	}

	// The outer policy must reject reviewer write access before invoking the host.
	outer := platform.Sandboxes{Exec: fixtureExec(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		return ports.ProcessResult{}, errors.New("sandbox probe must not run for unsupported role")
	})}
	_, err = outer.Prepare(t.Context(), ports.SandboxRequest{Role: ports.ProcessReviewer, Provider: ports.ProviderClaude, Policy: req.Sandbox, Worktree: work, RuntimeDir: run},
		ports.ExecRequest{Role: ports.ProcessReviewer, Argv: []string{binary}})
	requireCode(t, err, ports.ErrUnsupportedCapability)
}
