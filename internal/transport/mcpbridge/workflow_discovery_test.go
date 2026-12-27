package mcpbridge

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type workflowSchema struct {
	Properties map[string]workflowSchema
	Required   []string
	OneOf      []workflowSchema
	Items      *workflowSchema
	Type       any
}

func TestWorkflowLocalMCPDiscovery(t *testing.T) {
	principal := auth.Principal{Name: "fixture", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeControl: true}}
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	srv, err := newServerForTransport(&gateway.Gateway{}, principal, ingress.MCPStdio, false)
	if err != nil {
		t.Fatal(err)
	}
	server, err := srv.Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "fixture"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	schemas := map[string]workflowSchema{}
	for _, tool := range list.Tools {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema workflowSchema
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		schemas[tool.Name] = schema
	}
	t.Run("parent_submit", func(t *testing.T) {
		spec := schemas["ato_submit"].Properties["spec"]
		if len(spec.OneOf) != 3 {
			t.Fatalf("expected Git standalone, Git parent, and workspace variants, got %d", len(spec.OneOf))
		}
		variant := spec.OneOf[1]
		items := variant.Properties["children"].Items
		if items == nil {
			t.Fatal("parent variant does not describe children")
		}
		for _, worker := range []workflowSchema{variant.Properties["worker_contract"], items.Properties["worker_contract"]} {
			if len(worker.Required) == 0 || slices.Contains(worker.Required, "timeout_seconds") {
				t.Fatalf("worker timeout requirements: %v", worker.Required)
			}
		}
		if _, ok := items.Properties["execution_node_id"]; ok {
			t.Fatal("local child advertises remote placement")
		}
		if _, ok := schemas["ato_accept"]; ok {
			t.Fatal("controller can discover human approval")
		}
		for name := range schemas {
			if len(name) >= len("ato_workflow_") && name[:len("ato_workflow_")] == "ato_workflow_" {
				t.Fatalf("unexpected separate workflow operation %q", name)
			}
		}
	})
	t.Run("ordinary_workspace", func(t *testing.T) {
		submit := schemas["ato_submit"]
		workspace := submit.Properties["spec"].OneOf[2]
		if slices.Contains(submit.Required, "repo") || len(submit.OneOf) != 2 || workspace.Properties["materials"].Type != "array" {
			t.Fatal("ordinary submission is missing the repo-free schema")
		}
		for _, field := range []string{"repo", "base_ref", "children", "worktree"} {
			if _, ok := workspace.Properties[field]; ok {
				t.Fatalf("ordinary workspace exposes Git or graph field %q", field)
			}
		}
	})
	t.Run("input_materials", func(t *testing.T) {
		materials := schemas["ato_input_add"].Properties["materials"]
		if materials.Type != "array" || materials.Items == nil || materials.Items.Properties["path"].Type != "string" {
			t.Fatalf("input_add materials schema: %+v", materials)
		}
	})
}
