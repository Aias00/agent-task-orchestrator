package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (g *Gateway) github(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (any, error) {
	svc := g.Backend.GitHub
	if svc == nil {
		return nil, missing("GitHub")
	}
	repo, _ := args["repo"].(string)
	if op == ports.OpGithubBoard {
		year, _ := args["year"].(int64)
		date, _ := args["date"].(string)
		return svc.GitHubBoard(ctx, caller, ports.GitHubBoardQuery{Repo: ports.RepoAlias(repo), Year: int(year), Date: date})
	}
	key, _ := args["request_id"].(string)
	if op == ports.OpGithubPREvidence || op == ports.OpGithubPRRefresh {
		number, _ := args["number"].(int64)
		return svc.GitHubPREvidence(ctx, caller, ports.GitHubPRQuery{
			Repo: ports.RepoAlias(repo), Number: int(number), Key: ports.RequestKey(key), Refresh: op == ports.OpGithubPRRefresh,
		})
	}
	q := ports.GitHubMutation{Key: ports.RequestKey(key), Repo: ports.RepoAlias(repo)}
	if enabled, ok := args["enabled"].(bool); ok {
		q.Enabled = &enabled
	}
	if color, ok := args["color_tag"].(string); ok {
		q.ColorTag = &color
	}
	if op == ports.OpGithubRepoUpdate && q.Enabled == nil && q.ColorTag == nil {
		return nil, &ports.APIError{Code: ports.ErrUsage, Message: "enabled or color_tag is required."}
	}
	return svc.MutateGitHub(ctx, caller, op, q)
}
