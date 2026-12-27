package mcpbridge

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func connectTestMCP(t *testing.T, principal auth.Principal) *mcp.ClientSession {
	t.Helper()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	srv, err := newServerForTransport(&gateway.Gateway{}, principal, ingress.MCPStdio, false)
	if err != nil {
		t.Fatal(err)
	}
	server, err := srv.Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	client, err := mcp.NewClient(&mcp.Implementation{Name: "discovery-test"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func toolNames(tools []*mcp.Tool) map[string]bool {
	m := map[string]bool{}
	for _, tool := range tools {
		m[tool.Name] = true
	}
	return m
}

func catalogPayloadBytes(tools []*mcp.Tool) (int, error) {
	raw, err := json.Marshal(tools)
	if err != nil {
		return 0, err
	}
	return len(raw), nil
}

func TestPhaseDiscoveryReducesFootprintAndPreservesFallbackAndPermissions(t *testing.T) {
	fullPrincipal := auth.Principal{
		Name:      "controller",
		Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{
			ports.ScopeRead:     true,
			ports.ScopeControl:  true,
			ports.ScopeHuman:    true,
			ports.ScopeMaintain: true,
		},
	}
	client := connectTestMCP(t, fullPrincipal)

	// 1. Legacy client (no _meta): receives full authorized catalog untouched.
	legacy, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	fullBytes, err := catalogPayloadBytes(legacy.Tools)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacy.Tools) < 10 {
		t.Fatalf("expected full authorized catalog, got %d tools", len(legacy.Tools))
	}

	// 2. Planning phase + summary detail: focuses on validate/submit and significantly shrinks bytes.
	planning, err := client.ListTools(t.Context(), &mcp.ListToolsParams{
		Meta: mcp.Meta{"ato_phase": "planning", "ato_detail": "summary"},
	})
	if err != nil {
		t.Fatal(err)
	}
	planNames := toolNames(planning.Tools)
	if !planNames["ato_validate"] || !planNames["ato_submit"] || !planNames["ato_repositories"] {
		t.Fatalf("planning phase missing expected tools: %v", planNames)
	}
	if planNames["ato_stop"] || planNames["ato_answer"] {
		t.Fatalf("planning phase should not prioritize exception tools: %v", planNames)
	}
	planBytes, err := catalogPayloadBytes(planning.Tools)
	if err != nil {
		t.Fatal(err)
	}
	if !(planBytes < fullBytes/2) {
		t.Fatalf("expected planning+summary bytes (%d) to be less than half of full catalog (%d)", planBytes, fullBytes)
	}

	// 3. Progressive hydration: client requests full schema for one selected tool.
	hydrated, err := client.ListTools(t.Context(), &mcp.ListToolsParams{
		Meta: mcp.Meta{"ato_detail": "full", "ato_tools": []string{"ato_submit"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hydrated.Tools) != 1 || hydrated.Tools[0].Name != "ato_submit" {
		t.Fatalf("expected single hydrated ato_submit tool, got %+v", hydrated.Tools)
	}

	// 4. Unknown phase or role falls back to the full authorized catalog.
	fallback, err := client.ListTools(t.Context(), &mcp.ListToolsParams{
		Meta: mcp.Meta{"ato_phase": "nonexistent_phase"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fallback.Tools) != len(legacy.Tools) {
		t.Fatalf("unknown phase should fall back to all authorized tools: got %d, want %d", len(fallback.Tools), len(legacy.Tools))
	}
	meta, _ := fallback.Meta["ato_discovery"].(map[string]any)
	if meta["fallback"] != true {
		t.Fatalf("expected fallback=true in ato_discovery meta, got %+v", fallback.Meta)
	}
}

func TestPhaseDiscoveryNeverElevatesReadOnlyPermissions(t *testing.T) {
	readOnly := auth.Principal{
		Name:      "readonly-member",
		Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{
			ports.ScopeRead: true,
		},
	}
	client := connectTestMCP(t, readOnly)

	// Requesting exception phase must NEVER expose mutating/human tools to a read-only caller.
	res, err := client.ListTools(t.Context(), &mcp.ListToolsParams{
		Meta: mcp.Meta{"ato_phase": "exception"},
	})
	if err != nil {
		t.Fatal(err)
	}
	names := toolNames(res.Tools)
	for _, forbidden := range []string{"ato_stop", "ato_resume", "ato_answer", "ato_accept", "ato_recover", "ato_submit"} {
		if names[forbidden] {
			t.Fatalf("read-only principal exposed forbidden tool %q in exception phase", forbidden)
		}
	}
	if !names["ato_status"] || !names["ato_evidence"] {
		t.Fatalf("read-only principal should still see authorized exception-read tools: %v", names)
	}
	// Direct call to unauthorized tool still fails closed.
	if _, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ato_stop", Arguments: map[string]any{}}); err == nil {
		t.Fatal("expected unauthorized ato_stop call to be rejected")
	}
}
