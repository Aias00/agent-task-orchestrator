package host

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

const projectControlID = "local"

func (s *Services) openProjects(ctx context.Context) error {
	if s.App.NodeStore {
		return nil
	}
	if _, err := os.Stat(sqlite.ProjectPath(s.Layout.TasksDB)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	store, err := sqlite.OpenProjects(ctx, s.Layout.TasksDB, projectControlID, false)
	if err != nil {
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrUnsupportedVersion {
			// Continue serving existing task interfaces until an explicit upgrade.
			return nil
		}
		return err
	}
	s.ProjectStore = store
	s.Gateway.Backend.Projects = &application.Projects{Repository: store, Tasks: application.NativeProjectTasks{
		Authorizer: s.Gateway.Backend.Authorizer, Backend: s.App,
	}}
	s.Gateway.Backend.Projects.ResolveAttachment = s.resolveGitAttachment
	return nil
}

func (s *Services) MigrateProjects(ctx context.Context, cfg auth.Config) (ports.Project, error) {
	if s.App.NodeStore {
		return ports.Project{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := sqlite.MigrateProjects(ctx, s.Layout.TasksDB, projectControlID); err != nil {
		return ports.Project{}, err
	}
	if s.ProjectStore == nil {
		if err := s.openProjects(ctx); err != nil {
			return ports.Project{}, err
		}
	}
	a := s.Gateway.Backend.Projects
	if err := EnrollProjects(ctx, a.Repository, cfg); err != nil {
		return ports.Project{}, err
	}
	aliases := slices.Collect(maps.Keys(cfg.Repositories))
	if len(aliases) == 0 {
		aliases = slices.Collect(maps.Keys(s.Queries.Repos))
	}
	return a.DefaultLocalProject(ctx, auth.LocalCaller(), aliases)
}

func (s *Services) ConfigureProjectTasks(cfg auth.Config) {
	if a := s.Gateway.Backend.Projects; a != nil {
		a.Tasks = application.NativeProjectTasks{Authorizer: s.Gateway.Backend.Authorizer, Backend: s.App,
			Reload: func(ctx context.Context, c ports.Caller) (context.Context, error) {
				if c == auth.LocalCaller() {
					return ctx, nil
				}
				p := cfg.Principals[c.Principal]
				if p.Name != c.Principal || p.Authority != c.Authority {
					return ctx, contract.Error(ports.ErrForbidden, nil)
				}
				return auth.WithPrincipal(ctx, p), nil
			},
		}
	}
}

func (s *Services) resolveGitAttachment(ctx context.Context, c ports.Caller, ref ports.GitAttachment) (string, error) {
	grant, err := s.Gateway.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{
		Caller: c, Operation: ports.OpRepositories, Repo: &ref.Repository,
	})
	if err != nil {
		return "", err
	}
	if grant.Repo == nil || grant.Repo.Alias != ref.Repository {
		return "", contract.Error(ports.ErrNotFound, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	current, err := s.App.ResolveRepository(ctx, grant.Repo.Root)
	if err != nil || !repoMatches(current, *grant.Repo) {
		return "", contract.Error(ports.ErrBindingChanged, nil)
	}
	return gitops.ReadGitAttachment(ctx, current, ref)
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

func ServeProjectDispatches(ctx context.Context, a *application.Projects) {
	if a == nil {
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if ids, err := a.ReadyProjectDispatches(ctx, 16); err == nil {
			for _, id := range ids {
				if ctx.Err() != nil {
					return
				}
				_, _ = a.DispatchProjectIntent(ctx, id)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
