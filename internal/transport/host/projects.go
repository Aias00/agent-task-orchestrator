package host

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func LocalProjectControl() string {
	if id := os.Getenv("ATO_PROJECT_CONTROL_ID"); id != "" {
		return id
	}
	return "local"
}

// OpenProjectReads adds the project authorization ledger to BootstrapReadOnly.
func (s *Services) OpenProjectReads(ctx context.Context, cfg auth.Config) error {
	if s.App.NodeStore || s.ProjectStore != nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	s.ConfigureTaskReads(cfg)
	s.App.Authorization = s.Queries.Auth
	s.Gateway.Backend.Authorizer = s.Queries.Auth
	store, err := sqlite.OpenProjects(ctx, s.Layout.TasksDB, LocalProjectControl(), true)
	if err != nil {
		return err
	}
	s.ProjectStore = store
	s.configureProjects(cfg)
	return nil
}

func (s *Services) openProjects(ctx context.Context) error {
	if s.ProjectStore != nil || s.App.NodeStore && s.Controller == nil {
		return nil
	}
	if _, err := os.Stat(sqlite.ProjectPath(s.Layout.TasksDB)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err := s.OpenProjects(ctx, LocalProjectControl(), auth.Config{})
	if err != nil {
		var e *ports.APIError
		// Task-only readers can operate while the collaboration schema awaits upgrade.
		if errors.As(err, &e) && (e.Code == ports.ErrUnsupportedVersion || e.Code == ports.ErrBindingChanged) {
			return nil
		}
		return err
	}
	return nil
}

// OpenProjects binds collaboration to one control ledger for the lifetime of Services.
func (s *Services) OpenProjects(ctx context.Context, control string, cfg auth.Config) error {
	if s.App.NodeStore && s.Controller == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if s.ProjectStore != nil {
		if s.ProjectStore.Control().ID != control {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
	} else {
		store, err := sqlite.OpenProjects(ctx, s.Layout.TasksDB, control, false)
		if err != nil {
			return err
		}
		s.ProjectStore = store
	}
	s.configureProjects(cfg)
	if trust, ok := s.Queries.Auth.(LocalTrust); ok {
		s.configureExecutionBoard(trust)
	}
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

func ProjectRepositoryGrant(cfg auth.Config) func(context.Context, ports.Caller, ports.RepoAlias, ports.Scope) bool {
	return func(_ context.Context, c ports.Caller, alias ports.RepoAlias, scope ports.Scope) bool {
		if c == auth.LocalCaller() {
			_, exists := cfg.Repositories[alias]
			return exists
		}
		p, ok := cfg.Principals[c.Principal]
		return ok && p.Authority == c.Authority && p.Repos[alias] && p.Authority.GrantsScope(p.Scopes, scope)
	}
}

func (s *Services) configureProjects(cfg auth.Config) {
	if s.ProjectStore == nil {
		return
	}
	native := application.NativeProjectTasks{Authorizer: s.App.Authorization, Backend: s.App, Reload: ReloadProjectCaller(cfg), Queries: s.Queries, Commands: s.App}
	tasks := application.NativeTeamTasks{NativeProjectTasks: native, Queries: s.Queries}
	if s.ParentEngine != nil {
		tasks.Parents, tasks.Repair = s.Parents, s.ParentEngine.WithRepairEvidence(s.Queries, s.App.Authorization).GraphRepairLocal
	}
	a := s.Projects
	if a == nil {
		a = &application.Projects{Repository: s.ProjectStore}
		s.Projects = a
	}
	s.Gateway.Backend.ProjectCommands = a
	s.Gateway.Backend.ProjectQueries = a
	s.Gateway.Backend.Workbench = a
	s.Gateway.Backend.Automation = a
	s.Gateway.Backend.Dispatch = a
	s.Gateway.Backend.Identity = a
	a.Tasks, a.TeamTasks, a.TeamAuthorization = native, tasks, s.App.Authorization
	a.ResolveAttachment = s.resolveGitAttachment
	if s.Gateway.Backend.Resources != nil {
		a.ResourceAuth = s.App.Authorization
	}
	if cfg.Repositories == nil {
		cfg.Repositories = s.Queries.Repos
	}
	a.RepositoryGrant = ProjectRepositoryGrant(cfg)
	if s.Controller != nil {
		d := deployedProjectTasks{services: s, cfg: cfg}
		native.Authorizer, native.Backend, native.Queries, native.Commands = d, d, d, d
		tasks.NativeProjectTasks, tasks.Queries = native, d
		tasks.Parents, tasks.Repair = s.Controller, d.repair
		a.Tasks, a.TeamTasks, a.TeamAuthorization = native, tasks, d
		if s.Gateway.Backend.Resources != nil {
			a.ResourceAuth = d
		}
		a.TeamNodes = d.localNodes
		return
	}
	a.TeamNodes = func(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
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

func DispatchProjectBatch(ctx context.Context, a ports.ProjectDispatchService, report func(error)) {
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
func RunProjectDispatch(ctx context.Context, a ports.ProjectDispatchService, report func(error)) {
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
