package gateway

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (g *Gateway) parentAllowed(ctx context.Context, caller ports.Caller) func(ports.ActionHint) bool {
	cache := map[ports.ActionHint]bool{}
	return func(action ports.ActionHint) bool {
		if access, board := auth.BoardAccessFrom(ctx); board && !access.Answer &&
			(action.Operation == ports.OpAnswer || action.Operation == ports.OpInbox) {
			return false
		}
		action.Reason = ""
		if allowed, known := cache[action]; known {
			return allowed
		}
		allowed := caller == auth.LocalCaller()
		if g.Backend.Authorizer != nil {
			allowed = g.surfaceAuthority(ctx, caller, action.Operation, action.Target) == nil
		}
		cache[action] = allowed
		return allowed
	}
}

func (g *Gateway) parentActions(ctx context.Context, caller ports.Caller, id ports.TaskID) *ports.ActionItemsPage {
	_, shared := ports.ProjectEvidence(ctx, caller)
	if reader, ok := g.Backend.coreQueries().(ports.ActionItemsReader); ok && !shared {
		if result, err := reader.ActionItems(ctx, caller, ports.ActionItemsRequest{ParentID: &id, Limit: 100}); err == nil {
			return &result
		}
	}
	return nil
}

func (g *Gateway) parentOverview(ctx context.Context, caller ports.Caller, p ports.ParentSnapshot, allowed func(ports.ActionHint) bool) presentation.ParentOverview {
	page := g.parentActions(ctx, caller, p.Task.ID)
	out := presentation.OverviewAt(presentation.ParentSourceStatus(p, page), allowed, time.Now())
	out.Personal = presentation.PersonalActions(p, page, allowed)
	return out
}
