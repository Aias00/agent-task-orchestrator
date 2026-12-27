package gateway

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
)

func (g *Gateway) queryActivity(ctx context.Context, caller ports.Caller, args map[string]any) (any, error) {
	if g.Backend.coreQueries() == nil {
		return nil, missing("TaskQueries")
	}
	query := ports.ActivityQuery{Limit: 30}
	query.After, _ = args["after_cursor"].(string)
	if limit, ok := args["limit"].(int64); ok {
		query.Limit = int(limit)
	}
	view, err := g.Backend.coreQueries().Status(ctx, caller, ports.StatusRequest{Target: targetFromArgs(args), Activity: &query})
	if err != nil {
		return nil, err
	}
	return presentation.ActivityPage(view, time.Now()), nil
}
