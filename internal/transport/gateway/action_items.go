package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type sourceViewKey struct{}

// WithSourceView requests an opaque binding for unified list or inbox pagination.
func WithSourceView(ctx context.Context) context.Context {
	return context.WithValue(ctx, sourceViewKey{}, true)
}

func (g *Gateway) queryActionItems(ctx context.Context, c ports.Caller, args map[string]any) (any, error) {
	reader, ok := g.Backend.coreQueries().(ports.ActionItemsReader)
	if !ok {
		return nil, missing("ActionItemsReader")
	}
	var req ports.ActionItemsRequest
	req.IncludeViewDigest = ctx.Value(sourceViewKey{}) == true
	req.QuestionsOnly = args["questions_only"] == true || args["questions_only"] == "true"
	if value, ok := args["repo"].(string); ok {
		id := ports.RepoAlias(value)
		req.Repo = &id
	}
	if value, ok := args["node"].(string); ok {
		id := ports.NodeID(value)
		req.Node = &id
	}
	if value, ok := args["parent_task_id"].(string); ok {
		id := ports.TaskID(value)
		req.ParentID = &id
	}
	req.Cursor, _ = args["cursor"].(string)
	if value, ok := args["limit"].(int64); ok {
		req.Limit = int(value)
	}
	return reader.ActionItems(ctx, c, req)
}
