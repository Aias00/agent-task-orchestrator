package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStandaloneCodexWorkerPackagePreflight(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"bin", "codex-resources", "codex-path"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	executable := filepath.Join(root, "bin/codex")
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(executable, "#!/bin/sh\nexit 99\n", 0700)
	a := Adapter{Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: executable}},
		Exec: platform.Executor{}, Inspector: platform.Inspector{}}
	spec := ports.FrozenSpec{Contract: ports.WorkerContract{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}}}
	if err := a.ValidatePlacement(t.Context(), spec, false); err != nil {
		t.Fatalf("flat installation rejected: %v", err)
	}
	write(filepath.Join(root, "codex-package.json"), `{"layoutVersion":1,"variant":"codex","entrypoint":"bin/codex",
		"execServer":"bin/codex-exec-server","resourcesDir":"codex-resources","pathDir":"codex-path"}`, 0600)
	host := filepath.Join(root, "bin/codex-code-mode-host")
	if err := a.ValidatePlacement(t.Context(), spec, false); contract.PublicError(err).Code != ports.ErrUnsupportedCapability ||
		!strings.Contains(err.Error(), filepath.Base(host)) {
		t.Fatalf("missing worker helper was accepted: %v", err)
	}
	write(host, "#!/bin/sh\nexit 98\n", 0700)
	write(filepath.Join(root, "bin/codex-exec-server"), "#!/bin/sh\nexit 97\n", 0700)
	for _, dir := range []string{"codex-resources", "codex-path"} {
		write(filepath.Join(root, dir, "fixture"), "fixture", 0600)
	}
	if err := a.ValidatePlacement(t.Context(), spec, false); err != nil {
		t.Fatalf("complete package rejected: %v", err)
	}
	if err := os.Chmod(host, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.ValidatePlacement(t.Context(), spec, false); contract.PublicError(err).Code != ports.ErrUnsupportedCapability {
		t.Fatalf("incomplete replacement accepted: %v", err)
	}
}

func TestPlacementProbesOnlySelectedRoles(t *testing.T) {
	exe := fixtureExecutable(t)
	var probes []ports.SandboxRequest
	allowed := false
	a := Adapter{
		Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{
			ports.ProviderCodex: exe, ports.ProviderClaude: exe, ports.ProviderPi: exe,
		}},
		Exec: platform.Executor{}, Inspector: platform.Inspector{},
		Sandbox: migrationSandbox{diagnose: func(q ports.SandboxRequest) ports.CapabilityDiagnostic {
			probes = append(probes, q)
			return ports.CapabilityDiagnostic{Available: &allowed}
		}},
	}
	spec := ports.FrozenSpec{Contract: ports.WorkerContract{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}}}
	if err := a.ValidatePlacement(t.Context(), spec, false); err != nil || len(probes) != 0 {
		t.Fatalf("Codex placement probed unrelated sandboxes: %d probes, %v", len(probes), err)
	}
	member := ports.ReviewMemberConfig{Agent: ports.AgentSelection{Kind: ports.ProviderClaude}}
	spec.Reviewer = &ports.ReviewerConfig{Members: []ports.ReviewMemberConfig{member, member}}
	if err := a.ValidatePlacement(t.Context(), spec, true); err == nil || contract.PublicError(err).Code != ports.ErrUnsupportedCapability {
		t.Fatalf("review-only placement accepted an unavailable reviewer: %v", err)
	}
	allowed, probes = true, nil
	if err := a.ValidatePlacement(t.Context(), spec, false); err != nil {
		t.Fatal(err)
	}
	if len(probes) != 1 || probes[0].Provider != ports.ProviderClaude || probes[0].Role != ports.ProcessReviewer || probes[0].Policy.Mode != ports.SandboxReadOnly {
		t.Fatalf("expected one read-only Claude reviewer probe, got %+v", probes)
	}
}

func TestCodexPlacementDoesNotProbeUnselectedSandbox(t *testing.T) {
	provider := filepath.Join(t.TempDir(), "synthetic-provider")
	if err := os.WriteFile(provider, []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var probes []ports.SandboxRequest
	a := Adapter{Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{
		ports.ProviderCodex: provider, ports.ProviderClaude: provider, ports.ProviderPi: provider,
	}}, Exec: platform.Executor{}, Inspector: platform.Inspector{},
		Sandbox: migrationSandbox{diagnose: func(req ports.SandboxRequest) ports.CapabilityDiagnostic {
			probes = append(probes, req)
			available := false
			return ports.CapabilityDiagnostic{Available: &available}
		}}}
	spec := ports.FrozenSpec{Contract: ports.WorkerContract{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}}}
	if err := a.ValidatePlacement(t.Context(), spec, false); err != nil || len(probes) != 0 {
		t.Fatalf("Codex placement: probes=%v, err=%v", probes, err)
	}
	spec.Reviewer = &ports.ReviewerConfig{Members: []ports.ReviewMemberConfig{
		{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}},
		{Agent: ports.AgentSelection{Kind: ports.ProviderClaude}},
	}}
	if err := a.ValidatePlacement(t.Context(), spec, true); err == nil || contract.PublicError(err).Code != ports.ErrUnsupportedCapability {
		t.Fatalf("unavailable reviewer accepted: %v", err)
	}
	if len(probes) != 1 || probes[0].Provider != ports.ProviderClaude || probes[0].Role != ports.ProcessReviewer {
		t.Fatalf("reviewer probes = %v", probes)
	}
}

func TestPlacementProbesOnlySelectedAgents(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "fixture")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var probes []ports.SandboxRequest
	a := Adapter{Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{
		ports.ProviderCodex: executable, ports.ProviderClaude: executable, ports.ProviderCursor: executable,
	}}, Exec: platform.Executor{}, Inspector: platform.Inspector{}, Sandbox: migrationSandbox{
		diagnose: func(req ports.SandboxRequest) ports.CapabilityDiagnostic {
			probes = append(probes, req)
			available := false
			return ports.CapabilityDiagnostic{Available: &available}
		},
	}}
	spec := ports.FrozenSpec{Contract: ports.WorkerContract{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}}}
	if err := a.ValidatePlacement(t.Context(), spec, false); err != nil || len(probes) != 0 {
		t.Fatalf("Codex placement: err=%v sandbox probes=%v", err, probes)
	}
	spec.Reviewer = &ports.ReviewerConfig{Agent: ports.AgentSelection{Kind: ports.ProviderClaude}}
	if err := a.ValidatePlacement(t.Context(), spec, false); err == nil || len(probes) != 1 ||
		probes[0].Provider != ports.ProviderClaude || probes[0].Role != ports.ProcessReviewer {
		t.Fatalf("unavailable selected reviewer: err=%v sandbox probes=%v", err, probes)
	}
}
