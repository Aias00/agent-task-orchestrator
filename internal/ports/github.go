package ports

import "context"

// GitHub dashboard operations.
const (
	OpGithubBoard      Operation = "github_board"
	OpGithubSync       Operation = "github_sync"
	OpGithubRepoAdd    Operation = "github_repo_add"
	OpGithubRepoUpdate Operation = "github_repo_update"
	OpGithubRepoRemove Operation = "github_repo_remove"
)

// GitHubBoardQuery selects the cached dashboard snapshot to read.
type GitHubBoardQuery struct {
	Year int
	Date string
	Repo RepoAlias
}

// GitHubService serves the authorized GitHub dashboard and repository tracking.
type GitHubService interface {
	GitHubBoard(context.Context, Caller, GitHubBoardQuery) (any, error)
	GitHubSync(context.Context, Caller, RepoAlias) (any, error)
	GitHubRepoAdd(context.Context, Caller, RepoAlias, string) (any, error)
	GitHubRepoUpdate(context.Context, Caller, RepoAlias, *bool, *string) (any, error)
	GitHubRepoRemove(context.Context, Caller, RepoAlias) error
}
