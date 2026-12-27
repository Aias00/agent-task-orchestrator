package auth

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ActionItemsCursorKey(ctx context.Context, caller ports.Caller, localKey string) string {
	p, ok := PrincipalFromContext(ctx)
	if ok && p.Name == caller.Principal && p.Authority == caller.Authority && p.Token != "" {
		return p.Token
	}
	return localKey
}
