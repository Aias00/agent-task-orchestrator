package host

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func LocalProjectControl() string {
	if id := os.Getenv("ATO_PROJECT_CONTROL_ID"); id != "" {
		return id
	}
	return "local"
}

func (s *Services) openProjects(ctx context.Context) error {
	if s.App.NodeStore {
		return nil
	}
	if _, err := os.Stat(sqlite.ProjectPath(s.Layout.TasksDB)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	store, err := sqlite.OpenProjects(ctx, s.Layout.TasksDB, LocalProjectControl(), false)
	if err != nil {
		var e *ports.APIError
		// Task-only readers can operate while the collaboration schema awaits upgrade.
		if errors.As(err, &e) && e.Code == ports.ErrUnsupportedVersion {
			return nil
		}
		return err
	}
	s.ProjectStore = store
	s.configureProjects(auth.Config{})
	return nil
}

func ReloadProjectCaller(cfg auth.Config) func(context.Context, ports.Caller) (context.Context, error) {
	return func(ctx context.Context, c ports.Caller) (context.Context, error) {
		if c == auth.LocalCaller() {
			return ctx, nil
		}
		if len(cfg.Principals) == 0 {
			return nil, contract.Error(ports.ErrRequestUnresolved, nil)
		}
		p, ok := cfg.Principals[c.Principal]
		if !ok || c.Authority != p.Authority || !p.HasScope(ports.OpSubmit) {
			return nil, contract.Error(ports.ErrForbidden, nil)
		}
		return auth.WithPrincipal(ctx, p), nil
	}
}

func ProjectTriggerGrant(cfg auth.Config) func(ports.Caller, ports.RepoAlias, ports.Scope) bool {
	return func(c ports.Caller, alias ports.RepoAlias, scope ports.Scope) bool {
		if c == auth.LocalCaller() {
			_, exists := cfg.Repositories[alias]
			return exists
		}
		p, ok := cfg.Principals[c.Principal]
		return ok && p.Authority == c.Authority && p.Repos[alias] && p.Scopes[scope]
	}
}

func (s *Services) configureProjects(cfg auth.Config) {
	if s.ProjectStore == nil {
		return
	}
	native := application.NativeProjectTasks{Authorizer: s.App.Authorization, Backend: s.App, Queries: s.Queries, Commands: s.App, Reload: ReloadProjectCaller(cfg)}
	tasks := application.NativeTeamTasks{NativeProjectTasks: native, Queries: s.Queries}
	if s.ParentEngine != nil {
		tasks.Parents, tasks.Repair = s.Parents, s.ParentEngine.GraphRepairLocal
	}
	if s.Projects == nil {
		s.Projects = &application.Projects{Repository: s.ProjectStore, ResolveAttachment: s.resolveGitAttachment}
	}
	app := s.Projects
	s.Gateway.Backend.Projects = app
	app.Tasks, app.TeamTasks = native, tasks
	app.TeamAuthorization, app.ResourceAuth = s.App.Authorization, s.App.Authorization
	if cfg.Repositories == nil {
		cfg.Repositories = s.Queries.Repos
	}
	app.TriggerGrantCurrent = ProjectTriggerGrant(cfg)
	app.TeamNodes = func(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
		report, err := Doctor(ctx, s.Layout, false)
		if err != nil {
			return nil, err
		}
		repoNames := make([]ports.RepoAlias, 0, len(s.Queries.Repos))
		for alias := range s.Queries.Repos {
			repoNames = append(repoNames, alias)
		}
		return []ports.NodeObservation{{Ready: true, Current: true, Repositories: repoNames, Capabilities: report}}, nil
	}
}

func DispatchProjectBatch(ctx context.Context, a *application.Projects, report func(error)) {
	if a == nil {
		return
	}
	ready, err := a.ReadyProjectDispatches(ctx, 16)
	if err != nil {
		if ctx.Err() == nil {
			report(err)
		}
		return
	}
	for _, id := range ready {
		if ctx.Err() != nil {
			return
		}
		if _, err := a.DispatchProjectIntent(ctx, id); err != nil && ctx.Err() == nil {
			var e *ports.APIError
			if !errors.As(err, &e) || e.Code != ports.ErrBusy {
				report(err)
			}
		}
	}
}

// RunProjectDispatch works alongside the native scheduler, which is still
// responsible for all task placement, process execution and product admission.
func RunProjectDispatch(ctx context.Context, a *application.Projects, report func(error)) {
	if a == nil {
		return
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		DispatchProjectBatch(ctx, a, report)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
