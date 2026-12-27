package gateway

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestAllowsPrincipalFailsClosedWithoutVerifiedPrincipal(t *testing.T) {
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginREST, Principal: "ghost"}
	for _, required := range []bool{false, true} {
		if allowsPrincipal(context.Background(), caller, required, ports.OpStatus) {
			t.Fatalf("allowsPrincipal accepted a missing principal with required=%v", required)
		}
	}
}

func TestAllowsPrincipalTrustedCallersAndScopes(t *testing.T) {
	ctx := context.Background()
	if !allowsPrincipal(ctx, auth.LocalCaller(), false, ports.OpStatus) {
		t.Fatal("local caller was rejected")
	}
	cli := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "local"}
	if !allowsPrincipal(ctx, cli, false, ports.OpStatus) {
		t.Fatal("CLI caller was rejected")
	}
	reader := auth.Principal{Name: "reader", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	ctx = auth.WithPrincipal(ctx, reader)
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginREST, Principal: reader.Name}
	if !allowsPrincipal(ctx, caller, true, ports.OpStatus) {
		t.Fatal("verified principal with read scope was rejected")
	}
	if allowsPrincipal(ctx, caller, false, ports.OpAnswer) {
		t.Fatal("verified principal without human scope was accepted")
	}
	mismatch := caller
	mismatch.Principal = "other"
	if allowsPrincipal(ctx, mismatch, true, ports.OpStatus) {
		t.Fatal("mismatched caller identity was accepted")
	}
}

func TestGatewayCallRejectsNonCLICallerWithoutPrincipal(t *testing.T) {
	g := Gateway{Backend: Backend{Projector: presentation.New()}}
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginREST, Principal: "ghost"}
	result := g.Call(context.Background(), caller, ports.OpRepositories, map[string]any{})
	if result.OK || result.Error == nil || result.Error.Code != ports.ErrForbidden {
		t.Fatalf("Gateway.Call = %+v, want FORBIDDEN", result)
	}
}
