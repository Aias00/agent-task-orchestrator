package provider

import (
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewPlacementSandbox(t *testing.T) {
	readOnly, write := ports.SandboxReadOnly, ports.SandboxWorkspaceWrite
	for _, kind := range []ports.ProviderKind{ports.ProviderPi, ports.ProviderCursor, ports.ProviderClaude} {
		t.Run(string(kind), func(t *testing.T) {
			a := Adapter{
				Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{kind: fixtureExecutable(t)}},
				Exec:   platform.Executor{}, Inspector: platform.Inspector{},
			}
			for _, host := range []struct {
				name     string
				read, rw bool
			}{
				{"read-only", true, false}, {"workspace-write", false, true},
				{"both", true, true}, {"neither", false, false},
			} {
				t.Run(host.name, func(t *testing.T) {
					for _, mode := range []ports.SandboxMode{readOnly, write} {
						policy := ports.SandboxPolicy{Mode: mode}
						var probes []ports.SandboxRequest
						a.Sandbox = migrationSandbox{diagnose: func(q ports.SandboxRequest) ports.CapabilityDiagnostic {
							probes = append(probes, q)
							enabled := host.read
							if q.Policy.Mode == write {
								enabled = host.rw
							}
							return ports.CapabilityDiagnostic{Available: &enabled}
						}}
						spec := ports.FrozenSpec{Contract: ports.WorkerContract{
							Agent: ports.AgentSelection{Kind: kind, Transport: ports.WorkerBatch}, Sandbox: policy,
						}}
						err := a.ValidatePlacement(t.Context(), spec, false)
						want := host.read && mode == readOnly || host.rw && mode == write
						if (err == nil) != want || err != nil && contract.PublicError(err).Code != ports.ErrUnsupportedCapability {
							t.Fatalf("placement for %s: %v, want available=%v", mode, err, want)
						}
						if len(probes) != 1 || probes[0].Role != ports.ProcessWorker || probes[0].Provider != kind || !reflect.DeepEqual(probes[0].Policy, policy) {
							t.Fatalf("unexpected policy probes: %+v", probes)
						}
					}
				})
			}
			network := false
			policy := ports.SandboxPolicy{Mode: write, NetworkAccess: &network, WritableRoots: []string{"fixture-output"}}
			a.Sandbox = migrationSandbox{diagnose: func(q ports.SandboxRequest) ports.CapabilityDiagnostic {
				available := q.Policy.NetworkAccess == nil
				if !reflect.DeepEqual(q.Policy, policy) {
					t.Fatalf("frozen policy was not forwarded: %+v", q.Policy)
				}
				return ports.CapabilityDiagnostic{Available: &available}
			}}
			spec := ports.FrozenSpec{Contract: ports.WorkerContract{
				Agent: ports.AgentSelection{Kind: kind, Transport: ports.WorkerBatch}, Sandbox: policy,
			}}
			if err := a.ValidatePlacement(t.Context(), spec, false); contract.PublicError(err).Code != ports.ErrUnsupportedCapability {
				t.Fatalf("placement accepted an unsupported network policy: %v", err)
			}
		})
	}
	t.Run("doctor and read-only reviewer", func(t *testing.T) {
		kind := ports.ProviderClaude
		var probes []ports.SandboxRequest
		a := Adapter{
			Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{kind: fixtureExecutable(t)}},
			Exec:   recordedExec{workerHelp: kind},
			Sandbox: migrationSandbox{diagnose: func(q ports.SandboxRequest) ports.CapabilityDiagnostic {
				probes = append(probes, q)
				available := q.Policy.Mode == readOnly
				return ports.CapabilityDiagnostic{Available: &available}
			}},
		}
		report, err := a.Diagnose(t.Context(), ports.DoctorRequest{})
		if err != nil {
			t.Fatal(err)
		}
		var workers, reviewers int
		for _, probe := range probes {
			if probe.Provider != kind {
				t.Fatalf("unexpected sandbox probe: %+v", probe)
			}
			if probe.Role == ports.ProcessWorker {
				workers++
			} else if probe.Role == ports.ProcessReviewer && probe.Policy.Mode == readOnly {
				reviewers++
			}
		}
		for _, d := range report.Diagnostics {
			if d.Declaration.Provider == kind && d.Declaration.Name == "worker" && (d.Available == nil || !*d.Available) {
				t.Errorf("doctor summary omitted available read-only mode: %+v", d)
			}
		}
		if workers != 2 || reviewers != 1 {
			t.Fatalf("unexpected doctor probes: %+v", probes)
		}
		probes = nil
		spec := ports.FrozenSpec{
			Contract: ports.WorkerContract{Sandbox: ports.SandboxPolicy{Mode: write}},
			Reviewer: &ports.ReviewerConfig{Agent: ports.AgentSelection{Kind: kind}},
		}
		if err = a.ValidatePlacement(t.Context(), spec, true); err != nil || len(probes) != 1 ||
			probes[0].Role != ports.ProcessReviewer || probes[0].Policy.Mode != readOnly {
			t.Fatalf("verification-only placement did not use a read-only reviewer: probes=%+v err=%v", probes, err)
		}
	})
}
