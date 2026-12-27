package contract

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var workerCapabilities = []ports.WorkerCapability{
	{Provider: ports.ProviderCodex, Transport: ports.WorkerBatch, Protocol: ports.WorkerProtocolBatch},
	{Provider: ports.ProviderCodex, Transport: ports.WorkerAppServer, Protocol: ports.WorkerProtocolAppServer, LiveInput: true, QuotaRecovery: true},
	{Provider: ports.ProviderClaude, Transport: ports.WorkerBatch, Protocol: ports.WorkerProtocolBatch},
	{Provider: ports.ProviderCursor, Transport: ports.WorkerBatch, Protocol: ports.WorkerProtocolBatch},
	{Provider: ports.ProviderPi, Transport: ports.WorkerBatch, Protocol: ports.WorkerProtocolBatch},
	{Provider: ports.ProviderDSH, Transport: ports.WorkerBatch, Protocol: ports.WorkerProtocolNDJSON},
}

var workerKinds = func() []string {
	var kinds []string
	for _, entry := range workerCapabilities {
		if entry.Transport == ports.WorkerBatch {
			kinds = append(kinds, string(entry.Provider))
		}
	}
	return kinds
}()

func WorkerCapabilities() []ports.WorkerCapability {
	return slices.Clone(workerCapabilities)
}

func WorkerCapabilityFor(kind ports.ProviderKind, transport ports.WorkerTransport) (ports.WorkerCapability, bool) {
	if transport == "" {
		transport = ports.WorkerBatch
	}
	for _, entry := range workerCapabilities {
		if entry.Provider == kind && entry.Transport == transport {
			return entry, true
		}
	}
	return ports.WorkerCapability{}, false
}
