package host

import (
	"context"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// LocalQueries completes TaskQueries for standalone local authority. Parent and
// cluster projections remain on their respective TaskCommands backends.
type LocalQueries struct {
	App        *application.Local
	Parent     *application.ParentCommands
	Store      *sqlite.Local
	Git        *gitops.Repository
	Repos      map[ports.RepoAlias]ports.Repository
	Auth       ports.Authorizer
	Runtime    string
	Layout     Layout
	activities activitySamples
}

var _ ports.TaskQueries = (*LocalQueries)(nil)
var _ ports.ServiceHealth = (*LocalQueries)(nil)

func (q *LocalQueries) authorize(ctx context.Context, c ports.Caller, op ports.Operation, target *ports.TaskTarget, repo *ports.RepoAlias) error {
	if q.Auth == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	_, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Task: target, Repo: repo})
	return err
}

func (q *LocalQueries) Repositories(ctx context.Context, c ports.Caller) ([]ports.RepoAlias, error) {
	if err := q.authorize(ctx, c, ports.OpRepositories, nil, nil); err != nil {
		return nil, err
	}
	out := make([]ports.RepoAlias, 0, len(q.Repos))
	for alias := range q.Repos {
		if p, ok := auth.PrincipalFromContext(ctx); c.Origin == ports.OriginCLI || ok && p.Repos[alias] {
			out = append(out, alias)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (q *LocalQueries) WorktreeFacts(ctx context.Context, c ports.Caller, alias ports.RepoAlias) (any, error) {
	if err := q.authorize(ctx, c, ports.OpWorktreeFacts, nil, &alias); err != nil {
		return nil, err
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || !p.WorktreeRepos[alias] {
		return nil, contract.Error(ports.ErrForbidden, nil)
	}
	repo := q.Repos[alias]
	return q.Git.InspectWorktrees(ctx, repo, func(ctx context.Context, path, branch string) (string, string) {
		id := strings.TrimPrefix(branch, "ato/")
		if q.Store == nil || !contract.ValidID(id, "task") {
			return "", "unknown"
		}
		return q.Store.WorktreeCleanupLedger(ctx, repo, ports.TaskID(id), path)
	})
}

func (q *LocalQueries) Validate(ctx context.Context, c ports.Caller, src ports.SpecSource) (ports.ValidationReceipt, error) {
	return q.App.Validate(ctx, c, src)
}

func (q *LocalQueries) Binding(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.AgentBinding, error) {
	if err := q.authorize(ctx, c, ports.OpBinding, &ports.TaskTarget{TaskID: id}, nil); err != nil {
		return ports.AgentBinding{}, err
	}
	row, err := q.Store.Task(ctx, id)
	if err != nil {
		return ports.AgentBinding{}, err
	}
	return ports.AgentBinding{TaskID: id, Worker: row.Spec.Contract.Agent, Reviewer: row.Reviewer, Origin: row.Origin}, nil
}

func runID(r *ports.RunRecord) *ports.RunID {
	if r == nil {
		return nil
	}
	id := r.Binding.RunID
	return &id
}

func ptr[T any](v T) *T { return &v }
