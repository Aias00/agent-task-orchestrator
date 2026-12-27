package application

import (
	"context"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// GitHubStore is the cache-backed dashboard service used by GitHub.
type GitHubStore interface {
	Bindings() []github.Binding
	Board(context.Context, []string, int, string, string) (github.Board, error)
	Sync(context.Context, []string, string) (github.SyncResult, error)
	Add(context.Context, []string, string, string) (github.Repo, error)
	Update(context.Context, []string, string, *bool, *string) (github.Repo, error)
	Remove(context.Context, []string, string) error
}

// GitHub adapts the GitHub dashboard cache to the shared operation surface.
type GitHub struct {
	Service GitHubStore
	Local   *Local
	Repos   func(context.Context, ports.Caller, ports.Operation) ([]ports.RepoAlias, error)
}

var _ ports.GitHubService = GitHub{}

func (g GitHub) aliases(ctx context.Context, c ports.Caller, op ports.Operation, repo ports.RepoAlias) ([]string, error) {
	if g.Repos == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	repos, err := g.Repos(ctx, c, op)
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
	aliases, err := g.aliases(ctx, c, ports.OpGithubBoard, q.Repo)
	if err != nil {
		return nil, err
	}
	board, err := g.Service.Board(ctx, aliases, q.Year, q.Date, string(q.Repo))
	return board, githubError(err)
}

func (g GitHub) MutateGitHub(ctx context.Context, c ports.Caller, op ports.Operation, q ports.GitHubMutation) (any, error) {
	if g.Local == nil || !githubMutation(op) {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	aliases, err := g.aliases(ctx, c, op, q.Repo)
	if err != nil {
		return nil, err
	}
	// Reauthorize before replay. Bind the digest to the configured targets,
	// independent of tracking state, which the request itself may change.
	bindings := make(map[string]string)
	for _, b := range g.Service.Bindings() {
		if (q.Repo == "" || b.Alias == string(q.Repo)) && slices.Contains(aliases, b.Alias) {
			bindings[b.Alias] = b.FullName
		}
	}
	intent, err := intentFor(c, op, &q.Key, map[string]any{
		"repo": q.Repo, "enabled": q.Enabled, "color_tag": q.ColorTag, "bindings": bindings,
	}, nil, nil)
	if err != nil {
		return nil, err
	}
	return perform(ctx, g.Local, intent, nil, func(ctx context.Context) (any, error) {
		var out any
		var err error
		repo := string(q.Repo)
		switch op {
		case ports.OpGithubSync:
			out, err = g.Service.Sync(ctx, aliases, repo)
		case ports.OpGithubRepoAdd:
			color := ""
			if q.ColorTag != nil {
				color = *q.ColorTag
			}
			out, err = g.Service.Add(ctx, aliases, repo, color)
		case ports.OpGithubRepoUpdate:
			out, err = g.Service.Update(ctx, aliases, repo, q.Enabled, q.ColorTag)
		case ports.OpGithubRepoRemove:
			err = g.Service.Remove(ctx, aliases, repo)
		}
		return out, githubError(err)
	}, nil, nil)
}

func githubMutation(op ports.Operation) bool {
	switch op {
	case ports.OpGithubSync, ports.OpGithubRepoAdd, ports.OpGithubRepoUpdate, ports.OpGithubRepoRemove:
		return true
	}
	return false
}
