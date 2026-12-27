package contract

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestWorkerCapabilityRegistry(t *testing.T) {
	registry := WorkerCapabilities()
	seen := make(map[ports.WorkerCapability]bool)
	for _, declaration := range registry {
		selected, ok := WorkerCapabilityFor(declaration.Provider, declaration.Transport)
		if !ok || selected != declaration || seen[declaration] {
			t.Fatalf("worker capability has an ambiguous selection: %+v", declaration)
		}
		seen[declaration] = true
	}
	registry[0] = ports.WorkerCapability{}
	if _, ok := WorkerCapabilityFor(ports.ProviderCodex, ports.WorkerBatch); !ok {
		t.Fatal("caller modified the worker registry")
	}
	dsh, ok := WorkerCapabilityFor(ports.ProviderDSH, "")
	if !ok || dsh.Transport != ports.WorkerBatch || dsh.Protocol != ports.WorkerProtocolNDJSON || dsh.LiveInput {
		t.Fatalf("legacy DSH transport was changed: %+v", dsh)
	}
	if _, ok := WorkerCapabilityFor(ports.ProviderDSH, ports.WorkerAppServer); ok {
		t.Fatal("undeclared provider and transport combination was accepted")
	}
}
