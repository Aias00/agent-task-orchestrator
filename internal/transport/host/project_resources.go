package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/projectenv"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"golang.org/x/sys/unix"
)

func projectControlID() string {
	if id := os.Getenv("ATO_PROJECT_CONTROL_ID"); id != "" {
		return id
	}
	return "local"
}

func (s *Services) OpenProjectResources(ctx context.Context) error {
	if s.Gateway.Backend.Resources != nil {
		return nil
	}
	if s.App.NodeStore {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if _, err := os.Stat(sqlite.ProjectPath(s.Layout.TasksDB)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return err
	}
	store, err := sqlite.OpenProjects(ctx, s.Layout.TasksDB, projectControlID(), false)
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(s.Layout.StateRoot)
	if err != nil {
		_ = store.Close()
		return err
	}
	node, err := projectNode(root)
	if err != nil {
		_ = store.Close()
		return err
	}
	app := &application.Projects{Repository: store, ResourceAuth: s.Gateway.Backend.Authorizer, ResourceNode: node,
		Tasks: application.NativeProjectTasks{Authorizer: s.Gateway.Backend.Authorizer, Backend: s.App}}
	s.ProjectStore, s.Projects = store, app
	s.Gateway.Backend.Resources = app
	return nil
}

func projectNode(root string) (projectenv.Node, error) {
	node := projectenv.Node{ID: "local", Root: filepath.Join(root, "project-resources")}
	path := filepath.Join(root, "project-previews.json")
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return node, nil
	}
	if err != nil {
		return node, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0022 != 0 ||
		st.Size > 512<<10 || st.Nlink != 1 || int(st.Uid) != os.Geteuid() {
		return node, bad
	}
	decoder := json.NewDecoder(io.LimitReader(f, 512<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&node.Declarations); err != nil || decoder.Decode(new(any)) != io.EOF {
		return node, bad
	}
	seen := map[[2]string]bool{}
	for _, decl := range node.Declarations {
		key := [2]string{string(decl.Repository), decl.Name}
		if err := decl.Validate(); err != nil || seen[key] {
			return node, bad
		}
		seen[key] = true
	}
	return node, nil
}

// InitProjectResources is an explicit local operator migration. It preserves
// the existing control ID and seeds the default personal project if absent.
func (s *Services) InitProjectResources(ctx context.Context) (ports.Project, error) {
	if s.App.NodeStore {
		return ports.Project{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if err := sqlite.MigrateProjects(ctx, s.Layout.TasksDB, projectControlID()); err != nil {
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
