package mcpbridge

import (
	"errors"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestServerConstructionErrors(t *testing.T) {
	original := describeOperations
	t.Cleanup(func() { describeOperations = original })
	gw := &gateway.Gateway{}
	p := auth.Principal{Name: "reader", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}

	t.Run("discovery", func(t *testing.T) {
		want := errors.New("operation catalog unavailable")
		describeOperations = func(bool, bool) ([]contract.OperationDescription, error) { return nil, want }
		if srv, err := newServerForTransport(gw, p, ingress.MCPStdio, false); srv != nil || !errors.Is(err, want) {
			t.Fatalf("newServerForTransport returned %v, %v", srv, err)
		}
		if err := RunStdio(t.Context(), gw, p, false); !errors.Is(err, want) {
			t.Fatalf("RunStdio returned %v", err)
		}
		cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}}
		if handler, err := NewHTTP(gw, cfg, false); handler != nil || !errors.Is(err, want) {
			t.Fatalf("NewHTTP returned %v, %v", handler, err)
		}
	})

	t.Run("schema resolution", func(t *testing.T) {
		describeOperations = func(bool, bool) ([]contract.OperationDescription, error) {
			return []contract.OperationDescription{{Operation: ports.OpActionItems,
				Schema: []byte(`{"type":"object","properties":{"limit":{"$ref":"#/$defs/missing"}}}`)}}, nil
		}
		if srv, err := newServerForTransport(gw, p, ingress.MCPStdio, false); srv != nil || err == nil || !strings.Contains(err.Error(), "resolve ato_action_items") {
			t.Fatalf("newServerForTransport returned %v, %v", srv, err)
		}
	})
}
