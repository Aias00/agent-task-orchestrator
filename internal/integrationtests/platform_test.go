package integrationtests

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"golang.org/x/sys/unix"
)

func fixtureCodexBatchHelp() ports.ProcessResult {
	return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited,
		Stdout: []byte("Usage: codex exec [OPTIONS] --sandbox --json --output-schema --output-last-message")}
}

func TestC17ProviderPolicyAndPreExecFailure(t *testing.T) {
	root := isolated(t)
	work, run := filepath.Join(root, "work"), filepath.Join(root, "run")
	must(t, os.Mkdir(work, 0700))
	binary := filepath.Join(root, "synthetic-codex")
	must(t, os.WriteFile(binary, []byte("fixture, never executed"), 0700))
	calls := 0
	executor := fixtureExec(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		if r.Role == ports.ProcessProbe {
			return fixtureCodexBatchHelp(), nil
		}
		calls++
		for _, v := range []string{binary, "--sandbox", "workspace-write", "mcp_servers.configured.enabled=false", "sandbox_workspace_write.network_access=false"} {
			if !slices.Contains(r.Argv, v) {
				t.Fatalf("provider missed policy %q: %q", v, r.Argv)
			}
		}
		for _, v := range r.Argv {
			if strings.Contains(v, "local_binding") || strings.Contains(v, "mcp_servers.missing") || strings.Contains(v, "inject.name") {
				t.Fatalf("unexpected permission override: %q", v)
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
		CodexLocalSockets: []string{filepath.Join(root, "socket")},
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
