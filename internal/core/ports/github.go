package ports

import "context"

// GitHub dashboard operations.
const (
	OpGithubPREvidence Operation = "github_pr_evidence"
	OpGithubPRRefresh  Operation = "github_pr_evidence_refresh"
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

// GitHubPRQuery identifies a single PR in the caller's repository scope.
type GitHubPRQuery struct {
	Repo    RepoAlias
	Number  int
	Refresh bool
	Key     RequestKey
}

// GitHubMutation carries one validated repository change or sync request.
type GitHubMutation struct {
	Key      RequestKey
	Repo     RepoAlias
	Enabled  *bool
	ColorTag *string
}

// GitHubService serves the authorized GitHub dashboard and repository tracking.
type GitHubService interface {
	GitHubPREvidence(context.Context, Caller, GitHubPRQuery) (any, error)
	GitHubBoard(context.Context, Caller, GitHubBoardQuery) (any, error)
	MutateGitHub(context.Context, Caller, Operation, GitHubMutation) (any, error)
}
