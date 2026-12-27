package mcpbridge

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRouterToolProfileStripsMutatingAndMaintenanceTools(t *testing.T) {
	principal := auth.Principal{
		Name:        "hub-router",
		Authority:   ports.LocalAuthority,
		ToolProfile: auth.ToolProfileRouter,
		Scopes: map[ports.Scope]bool{
			ports.ScopeRead:     true,
			ports.ScopeControl:  true,
			ports.ScopeMaintain: true,
		},
	}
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
	client, err := mcp.NewClient(&mcp.Implementation{Name: "router-fixture"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range list.Tools {
		seen[tool.Name] = true
	}

	// Router MUST retain read, preflight/validate, and dispatch/submit tools.
	for _, want := range []string{"ato_repositories", "ato_status", "ato_list", "ato_evidence", "ato_reviews", "ato_validate", "ato_submit"} {
		if !seen[want] {
			t.Fatalf("router profile missing required tool %q (seen=%v)", want, seen)
		}
	}
	// Router MUST physically strip direct execution-mutating & maintenance tools.
	for _, forbidden := range []string{"ato_stop", "ato_resume", "ato_input_add", "ato_resolve", "ato_runtime_drain", "ato_accept", "ato_answer"} {
		if seen[forbidden] {
			t.Fatalf("router profile exposed forbidden tool %q", forbidden)
		}
	}

	// Direct invocation of a stripped tool must fail closed at MCP middleware.
	if _, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ato_input_add", Arguments: map[string]any{}}); err == nil {
		t.Fatal("expected stripped tool ato_input_add to be rejected")
	}
}
