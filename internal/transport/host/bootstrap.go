package host

import (
	"context"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

// Services holds role-specific drivers surfaced to CLI subcommands.
type Services struct {
	Gateway  *gateway.Gateway
	Layout   Layout
	Local    *sqlite.Local
	Requests *sqlite.Requests
	App      *application.Local
	Queries  *LocalQueries
	Runtime  *RuntimeHost
	Node     *cluster.Node
	NodeRPC  cluster.RPCHandler
	Cluster  cluster.Service
}

// Bootstrap opens durable state when present and wires gateway backends.
// Missing ATO_HOME or tasks.db keeps transport handlers unimplemented (no stub success).
func Bootstrap(ctx context.Context) (*Services, error) {
	layout := LayoutFromEnv()
	proj := presentation.New()
	codec := contract.Codec{}
	services := &Services{Layout: layout, Gateway: &gateway.Gateway{Backend: gateway.Backend{Projector: proj, Codec: codec}}}
	if _, err := os.Stat(layout.TasksDB); err != nil {
		return services, nil
	}
	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", false, platform.Inspector{})
	if err != nil {
		return services, err
	}
	services.Local = store
	journal, err := sqlite.OpenRequests(ctx, sqlite.RequestPath(layout.TasksDB), codec, false)
	if err != nil {
		return services, err
	}
	services.Requests = journal
	repos := repositoriesFromEnv(layout.Home)
	git := &gitops.Repository{
		WorktreesDir:  layout.WorktreesDir,
		ArtifactsDir:  layout.ArtifactsDir,
		CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := store.Task(ctx, b.ID)
			if err != nil {
				return ports.FrozenSpec{}, err
			}
			return row.Spec, nil
		},
	}
	exe, _ := os.Executable()
	auth := LocalTrust{Rows: store}
	app := &application.Local{
		Rows: store, Runs: store, Control: store, Material: store, Journal: journal,
		Authorization: auth, Codec: codec, Worktrees: git, Products: git, Launcher: NewLauncher(store, layout, exe),
		Stopper: NewStopper(store, layout), Locks: platform.Locks{}, StateRoot: layout.Home,
		ResolveRepository: resolveRepo(repos), NodeStore: nodeJournalExists(layout.NodeJournalDB),
	}
	queries := &LocalQueries{App: app, Store: store, Git: git, Repos: repos, Auth: auth, Runtime: layout.RuntimeRoot}
	runtimeHost := &RuntimeHost{App: app, Queries: queries}
	services.App, services.Queries, services.Runtime = app, queries, runtimeHost
	services.Gateway.Backend = gateway.Backend{
		Commands:   app,
		Queries:    queries,
		Health:     queries,
		Authorizer: auth,
		Journal:    journal,
		Codec:      codec,
		Projector:  proj,
	}
	return services, nil
}

func repositoriesFromEnv(home string) map[ports.RepoAlias]ports.Repository {
	out := map[ports.RepoAlias]ports.Repository{}
	if root := os.Getenv("ATO_REPO_ROOT"); root != "" {
		alias := ports.RepoAlias(os.Getenv("ATO_REPO_ALIAS"))
		if alias == "" {
			alias = "default"
		}
		key := os.Getenv("ATO_REPO_KEY")
		if key == "" {
			key = filepath.Join(root, ".git")
		}
		out[alias] = ports.Repository{Alias: alias, Root: root, Key: ports.RepoKey(key)}
	}
	_ = home
	return out
}

func resolveRepo(repos map[ports.RepoAlias]ports.Repository) func(context.Context, string) (ports.Repository, error) {
	return func(_ context.Context, alias string) (ports.Repository, error) {
		if repo, ok := repos[ports.RepoAlias(alias)]; ok {
			return repo, nil
		}
		for _, repo := range repos {
			if string(repo.Alias) == alias || repo.Root == alias {
				return repo, nil
			}
		}
		return ports.Repository{}, contract.Error(ports.ErrNotFound, nil)
	}
}

func nodeJournalExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ServeInternalExecutor handles the private child argv before normal CLI parsing.
// handled is true when argv requests the internal executor role.
func ServeInternalExecutor(ctx context.Context, argv []string, s *Services) (handled bool, err error) {
	if s == nil || s.Local == nil {
		return false, nil
	}
	ok, err := runtime.ServeExecutor(ctx, argv, s.Local, nil)
	return ok, err
}
