package auth

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// BoardAccess is an upper bound on a personal workbench read. It never
// grants access to a task or authorizes a mutation on a controller.
type BoardAccess struct {
	Answer  bool
	Control bool
	Recover bool
}

type boardAccessKey struct{}

func WithBoardAccess(ctx context.Context, access BoardAccess) context.Context {
	if prior, ok := BoardAccessFrom(ctx); ok {
		access.Answer = access.Answer && prior.Answer
		access.Control = access.Control && prior.Control
		access.Recover = access.Recover && prior.Recover
	}
	return context.WithValue(ctx, boardAccessKey{}, access)
}

func BoardAccessFrom(ctx context.Context) (BoardAccess, bool) {
	a, ok := ctx.Value(boardAccessKey{}).(BoardAccess)
	return a, ok
}

func (p Principal) BoardAccess() BoardAccess {
	return BoardAccess{Answer: p.HasScope(ports.OpAnswer) && p.HasScope(ports.OpInbox), Control: p.HasScope(ports.OpResume), Recover: p.HasScope(ports.OpRecover)}
}

// A peer must acknowledge the exact requested ceiling. Older peers may
// otherwise return counts or decisions based on their broader grant.
const BoardAccessHeader = "ATO-Board-Access"

func (a BoardAccess) Wire() string {
	var permissions []string
	if a.Answer {
		permissions = append(permissions, "answer")
	}
	if a.Control {
		permissions = append(permissions, "control")
	}
	if a.Recover {
		permissions = append(permissions, "recover")
	}
	if len(permissions) == 0 {
		return "v2-read"
	}
	return "v2-" + strings.Join(permissions, "-")
}

func ParseBoardAccess(raw string) (BoardAccess, bool) {
	a := BoardAccess{
		Answer: strings.Contains(raw, "-answer"), Control: strings.Contains(raw, "-control"), Recover: strings.Contains(raw, "-recover"),
	}
	wire := a.Wire()
	if raw == wire || !a.Recover && raw == "v1-"+strings.TrimPrefix(wire, "v2-") {
		return a, true
	}
	return BoardAccess{}, false
}
