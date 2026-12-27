package validate

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRepositoryProvisionTransportArguments(t *testing.T) {
	args := map[string]any{"node": "edge", "remote": "https://EXAMPLE.invalid/team/repo.git", "request_id": "provision-1"}
	got, err := ClusterArguments(ports.OpRepositoryProvision, args)
	if err != nil || got["remote"] != "https://example.invalid/team/repo.git" || got["node"] != "edge" {
		t.Fatalf("cluster provisioning = %v, %v", got, err)
	}
	if _, err := Arguments(ports.OpRepositoryProvision, args); err == nil {
		t.Fatal("local transport accepted cluster provisioning")
	}
	args["unexpected"] = true
	if _, err := ClusterArguments(ports.OpRepositoryProvision, args); err == nil {
		t.Fatal("accepted an unknown provisioning field")
	}
}
