package host

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (s *Services) MigrateProjects(ctx context.Context, cfg auth.Config) (ports.Project, error) {
	if s.App.NodeStore && s.Controller == nil {
		return ports.Project{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := sqlite.MigrateProjects(ctx, s.Layout.TasksDB, LocalProjectControl()); err != nil {
		return ports.Project{}, err
	}
	if err := s.OpenProjects(ctx, LocalProjectControl(), cfg); err != nil {
		return ports.Project{}, err
	}
	a := s.Projects
	if err := EnrollProjects(ctx, a.Repository, cfg); err != nil {
		return ports.Project{}, err
	}
	aliases := slices.Collect(maps.Keys(cfg.Repositories))
	if len(aliases) == 0 {
		aliases = slices.Collect(maps.Keys(s.Queries.Repos))
	}
	return a.DefaultLocalProject(ctx, auth.LocalCaller(), aliases)
}

func (s *Services) resolveGitAttachment(ctx context.Context, c ports.Caller, ref ports.GitAttachment, source *ports.GitAttachmentSource) (out ports.GitAttachmentData, err error) {
	grant, err := s.Gateway.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{
		Caller: c, Operation: ports.OpRepositories, Repo: &ref.Repository,
	})
	if err != nil {
		return out, err
	}
	if grant.Repo == nil || grant.Repo.Alias != ref.Repository {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	current, err := s.App.ResolveRepository(ctx, grant.Repo.Root)
	if err != nil || !repoMatches(current, *grant.Repo) {
		return out, contract.Error(ports.ErrBindingChanged, nil)
	}
	out.Source.Repository = current
	if source != nil && *source != out.Source {
		return out, contract.Error(ports.ErrBindingChanged, nil)
	}
	out.Text, err = gitops.ReadGitAttachment(ctx, current, ref)
	return out, err
}

func EnrollProjects(ctx context.Context, repo ports.ProjectRepository, cfg auth.Config) error {
	admin := application.ProjectIdentityAdmin{Repository: repo}
	for _, p := range cfg.Principals {
		if err := admin.EnrollConfigured(ctx, p.Name, p.Personal); err != nil {
			return err
		}
	}
	return nil
}
