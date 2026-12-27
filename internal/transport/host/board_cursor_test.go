package host

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestConfiguredLocalBoardCursorKeyTracksAuthenticatedView(t *testing.T) {
	ctx := t.Context()
	services := &Services{App: &application.Local{NodeStore: true}, Gateway: &gateway.Gateway{}}
	services.configureExecutionBoard(LocalTrust{})
	reader := services.Gateway.Backend.Board.(application.ExecutionBoard).Reader.(sqlite.ExecutionBoard)
	principal := auth.Principal{Name: "alice", Token: "fixture-token", Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"fixture": true}}
	caller := auth.NetworkCaller(principal, ports.OriginREST, principal.Authority)
	key := func(p auth.Principal) string { return reader.CursorKeyFor(auth.WithPrincipal(ctx, p), caller) }
	first := key(principal)
	if len(first) != 32 || key(principal) != first {
		t.Fatal("authenticated cursor key is not stable")
	}
	rotated := principal
	rotated.Token = "fixture-rotated-token"
	if key(rotated) == first {
		t.Error("token rotation retained the previous cursor key")
	}
	grant := principal
	grant.Repos = map[ports.RepoAlias]bool{"different": true}
	if key(grant) == first {
		t.Error("changed repository grants retained the previous cursor key")
	}
	local := reader.CursorKeyFor(ctx, auth.LocalCaller())
	if len(local) != 32 || local == first || newExecutionBoardCursorKey()(ctx, auth.LocalCaller()) == local {
		t.Error("local cursor key is not independent per board reader")
	}
	configs := auth.NewConfigStore(auth.Config{})
	pinned := auth.WithConfig(ctx, configs.Current())
	configs.Swap(auth.Config{})
	if reader.PolicyGeneration(pinned) != 1 || reader.PolicyGeneration(auth.WithConfig(ctx, configs.Current())) != 2 {
		t.Error("cursor policy generation did not follow the pinned configuration")
	}
}
