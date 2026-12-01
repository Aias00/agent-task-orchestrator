package node

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestProviderMigrationV1OuterFacts(t *testing.T) {
	yes, no := true, false
	binding := ports.NodeBinding{Cluster: "cluster", Node: "node", Instance: "instance"}
	fixture := &providerMigrationNode{health: ports.NodeObservation{Binding: binding, Ready: true, Capabilities: ports.DoctorReport{
		Diagnostics: []ports.CapabilityDiagnostic{
			{Declaration: ports.CapabilityDeclaration{Name: "worker", Role: ports.ProcessWorker, Provider: ports.ProviderCursor}, Installed: &yes, Available: &yes},
			{Declaration: ports.CapabilityDeclaration{Name: "worker", Role: ports.ProcessWorker, Provider: ports.ProviderPi}, Installed: &no, Available: &no},
			{Declaration: ports.CapabilityDeclaration{Name: "worker", Role: ports.ProcessWorker, Provider: ports.ProviderCodex}, Installed: &yes, Available: &yes},
			{Declaration: ports.CapabilityDeclaration{Name: "reviewer", Role: ports.ProcessReviewer, Provider: ports.ProviderAGY}, Installed: &yes, Available: &yes},
			{Declaration: ports.CapabilityDeclaration{Name: "outer_sandbox.read-only", Role: ports.ProcessWorker, Provider: ports.ProviderCursor}, Available: &yes},
			{Declaration: ports.CapabilityDeclaration{Name: "outer_sandbox.workspace-write", Role: ports.ProcessWorker, Provider: ports.ProviderCursor}, Available: &no, Detail: "synthetic mode denial"},
			{Declaration: ports.CapabilityDeclaration{Name: "outer_sandbox.read-only", Role: ports.ProcessReviewer, Provider: ports.ProviderAGY}, Available: &yes},
		},
	}}}
	h := Handler{Identity: Identity{ClusterID: binding.Cluster, NodeID: binding.Node}, Node: fixture, Binding: binding}
	res := h.dispatch(t.Context(), RPCRequest{Protocol: 1, ClusterID: binding.Cluster, NodeID: binding.Node, Operation: "health"})
	var got struct {
		Capabilities struct {
			Protocol     int                                             `json:"protocol"`
			CLIAvailable map[string]map[string]bool                      `json:"cli_available"`
			AdapterModes map[string]map[string]map[string]map[string]any `json:"adapter_modes"`
		} `json:"capabilities"`
	}
	if !res.OK || json.Unmarshal(res.Data, &got) != nil {
		t.Fatalf("legacy capability reply: %+v", res)
	}
	data := got.Capabilities
	cursor := data.AdapterModes["workers"]["cursor"]
	agy := data.AdapterModes["reviewers"]["agy"]
	if data.Protocol != 1 || data.CLIAvailable["workers"]["pi"] ||
		cursor["read-only"]["available"] != true || cursor["workspace-write"]["available"] != false ||
		agy["read-only"]["available"] != true || data.AdapterModes["workers"]["codex"]["workspace-write"]["available"] != true {
		t.Fatalf("legacy capability roles/modes: %+v", data)
	}
	if _, advertised := cursor["read-only"]["network_disabled"]; advertised {
		t.Fatalf("offline compatibility behavior changed: %+v", cursor)
	}
}

type providerMigrationNode struct {
	ports.NodeRPC
	health ports.NodeObservation
}

func (n *providerMigrationNode) Health(context.Context, ports.NodeBinding) (ports.NodeObservation, error) {
	return n.health, nil
}
