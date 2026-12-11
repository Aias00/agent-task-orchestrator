package mcpbridge

import (
	"context"
	"encoding/json"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestActionItemsSchemaEnforcedOnMCPCall(t *testing.T) {
	ctx := t.Context()
	gw := &gateway.Gateway{}
	principal := auth.Principal{
		Name:      "reader",
		Scopes:    map[ports.Scope]bool{ports.ScopeRead: true},
		Authority: ports.LocalAuthority,
	}
	srv, err := newServer(gw, principal)
	if err != nil {
		t.Fatal(err)
	}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test-client", Version: "1"}, nil)
	t1, t2 := mcpsdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	// Invalid field / bad limit must be rejected before gateway dispatch (no panic on nil Backend.Queries).
	for _, bad := range []map[string]any{
		{"unknown_field": "bad"},
		{"limit": 0},
	} {
		res, err := session.CallTool(context.Background(), &mcpsdk.CallToolParams{
			Name:      "ato_action_items",
			Arguments: bad,
		})
		if err == nil {
			if !res.IsError {
				t.Fatalf("expected error for invalid action_items args %v, got %+v", bad, res)
			}
			var env envelope.Result
			if raw, ok := res.Content[0].(*mcpsdk.TextContent); ok && json.Unmarshal([]byte(raw.Text), &env) == nil {
				if env.Error == nil || env.Error.Code != ports.ErrUsage {
					t.Fatalf("expected ErrUsage for %v, got %+v", bad, env)
				}
			}
		}
	}
	// Verify schemaValue converts json.Number integers cleanly for jsonschema validation.
	schema, err := actionItemsSchema(ports.LocalAuthority)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve actionItemsSchema: %v", err)
	}
	if err := resolved.Validate(schemaValue(map[string]any{"repo": "demo", "limit": json.Number("5")})); err != nil {
		t.Fatalf("expected valid action_items args with json.Number limit to pass schema validation, got %v", err)
	}
}
