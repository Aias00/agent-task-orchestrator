package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/projectenv"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (s *Services) OpenProjectResources(ctx context.Context) error {
	if s.Gateway.Backend.Resources != nil {
		return nil
	}
	if s.App.NodeStore && s.Controller == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if _, err := os.Stat(sqlite.ProjectPath(s.Layout.TasksDB)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return err
	}
	if s.ProjectStore == nil {
		if err := s.OpenProjects(ctx, LocalProjectControl(), auth.Config{}); err != nil {
			return err
		}
	}
	root, err := filepath.EvalSymlinks(s.Layout.StateRoot)
	if err != nil {
		return err
	}
	app := s.Projects
	app.ResourceAuth, app.ResourceNode = app.TeamAuthorization, projectNode(root)
	s.Gateway.Backend.Resources = app
	return nil
}

func projectNode(root string) projectenv.Node {
	return projectenv.Node{ID: "local", Root: filepath.Join(root, "project-resources"), TeardownOnly: true}
}

// InitProjectResources is an explicit local operator migration. It preserves
// the existing control ID and seeds the default personal project if absent.
func (s *Services) InitProjectResources(ctx context.Context) (ports.Project, error) {
	if s.App.NodeStore && s.Controller == nil {
		return ports.Project{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := sqlite.MigrateProjects(ctx, s.Layout.TasksDB, LocalProjectControl()); err != nil {
		return ports.Project{}, err
	}
	if err := s.OpenProjectResources(ctx); err != nil {
		return ports.Project{}, err
	}
	repos := make([]ports.RepoAlias, 0, len(s.Queries.Repos))
	for alias := range s.Queries.Repos {
		repos = append(repos, alias)
	}
	slices.Sort(repos)
	return s.Projects.DefaultLocalProject(ctx, auth.LocalCaller(), repos)
}
