package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (g *Gateway) github(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (any, error) {
	svc := g.Backend.GitHub
	if svc == nil {
		return nil, missing("GitHub")
	}
	switch op {
	case ports.OpGithubBoard:
		q := ports.GitHubBoardQuery{}
		if year, ok := args["year"].(int64); ok {
			q.Year = int(year)
		}
		q.Date, _ = args["date"].(string)
		if repo, ok := args["repo"].(string); ok {
			q.Repo = ports.RepoAlias(repo)
		}
		return svc.GitHubBoard(ctx, caller, q)
	case ports.OpGithubSync:
		repo, _ := args["repo"].(string)
		return svc.GitHubSync(ctx, caller, ports.RepoAlias(repo))
	case ports.OpGithubRepoAdd:
		repo, _ := args["repo"].(string)
		color, _ := args["color_tag"].(string)
		return svc.GitHubRepoAdd(ctx, caller, ports.RepoAlias(repo), color)
	case ports.OpGithubRepoUpdate:
		repo, _ := args["repo"].(string)
		var enabled *bool
		if v, ok := args["enabled"].(bool); ok {
			enabled = &v
		}
		var color *string
		if v, ok := args["color_tag"].(string); ok {
			color = &v
		}
		if enabled == nil && color == nil {
			return nil, &ports.APIError{Code: ports.ErrUsage, Message: "enabled or color_tag is required."}
		}
		return svc.GitHubRepoUpdate(ctx, caller, ports.RepoAlias(repo), enabled, color)
	case ports.OpGithubRepoRemove:
		repo, _ := args["repo"].(string)
		return nil, svc.GitHubRepoRemove(ctx, caller, ports.RepoAlias(repo))
	}
	return nil, missing("GitHub")
}
