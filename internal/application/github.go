package application

import (
	"context"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/github"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// GitHubStore is the cache-backed dashboard service used by GitHub.
type GitHubStore interface {
	Board(context.Context, []string, int, string, string) (github.Board, error)
	Sync(context.Context, []string, string) (github.SyncResult, error)
	Add(context.Context, []string, string, string) (github.Repo, error)
	Update(context.Context, []string, string, *bool, *string) (github.Repo, error)
	Remove(context.Context, []string, string) error
}

// GitHub adapts the GitHub dashboard cache to the shared operation surface.
type GitHub struct {
	Service GitHubStore
	Repos   func(context.Context, ports.Caller) ([]ports.RepoAlias, error)
}

var _ ports.GitHubService = GitHub{}

func (g GitHub) aliases(ctx context.Context, c ports.Caller, repo ports.RepoAlias) ([]string, error) {
	if g.Repos == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	repos, err := g.Repos(ctx, c)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(repos))
	found := repo == ""
	for _, r := range repos {
		out = append(out, string(r))
		if r == repo {
			found = true
		}
	}
	if !found {
		return nil, contract.Error(ports.ErrForbidden, nil)
	}
	return out, nil
}

func githubError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, github.ErrNotFound):
		return contract.Error(ports.ErrNotFound, nil)
	case errors.Is(err, github.ErrForbidden):
		return contract.Error(ports.ErrForbidden, nil)
	case errors.Is(err, github.ErrUsage):
		return contract.Error(ports.ErrUsage, nil)
	default:
		return err
	}
}

func (g GitHub) GitHubBoard(ctx context.Context, c ports.Caller, q ports.GitHubBoardQuery) (any, error) {
	aliases, err := g.aliases(ctx, c, q.Repo)
	if err != nil {
		return nil, err
	}
	board, err := g.Service.Board(ctx, aliases, q.Year, q.Date, string(q.Repo))
	return board, githubError(err)
}

func (g GitHub) GitHubSync(ctx context.Context, c ports.Caller, repo ports.RepoAlias) (any, error) {
	aliases, err := g.aliases(ctx, c, repo)
	if err != nil {
		return nil, err
	}
	result, err := g.Service.Sync(ctx, aliases, string(repo))
	return result, githubError(err)
}

func (g GitHub) GitHubRepoAdd(ctx context.Context, c ports.Caller, repo ports.RepoAlias, colorTag string) (any, error) {
	aliases, err := g.aliases(ctx, c, repo)
	if err != nil {
		return nil, err
	}
	out, err := g.Service.Add(ctx, aliases, string(repo), colorTag)
	return out, githubError(err)
}

func (g GitHub) GitHubRepoUpdate(ctx context.Context, c ports.Caller, repo ports.RepoAlias, enabled *bool, colorTag *string) (any, error) {
	aliases, err := g.aliases(ctx, c, repo)
	if err != nil {
		return nil, err
	}
	out, err := g.Service.Update(ctx, aliases, string(repo), enabled, colorTag)
	return out, githubError(err)
}

func (g GitHub) GitHubRepoRemove(ctx context.Context, c ports.Caller, repo ports.RepoAlias) error {
	aliases, err := g.aliases(ctx, c, repo)
	if err != nil {
		return err
	}
	return githubError(g.Service.Remove(ctx, aliases, string(repo)))
}
