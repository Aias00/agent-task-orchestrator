package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func runCollaboration(ctx context.Context, opts Options, c ports.Caller, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	fs := flag.NewFlagSet(argv[0], flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	switch argv[0] {
	case "principal":
		if opts.Host == nil || opts.Host.Projects == nil || c != auth.LocalCaller() {
			return emit(opts, envelope.Fail(ports.ErrForbidden, "", nil))
		}
		a := opts.Host.Projects
		return projectPrincipal(ctx, opts, fs, argv[1:], a.Repository, nil)
	case "dispatch-pending":
		config := fs.String("config", "", "local server configuration")
		if fs.Parse(argv[1:]) != nil || fs.NArg() != 0 || opts.Gateway.Backend.Dispatch == nil || c != auth.LocalCaller() {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		if *config != "" {
			if opts.Host == nil {
				return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
			}
			cfg, err := LoadServerConfig(ctx, *config)
			if err == nil {
				err = opts.Host.ConfigureLocal(cfg)
			}
			if err != nil {
				return emit(opts, envelope.FromError(err))
			}
		}
		var result error
		host.DispatchProjectBatch(ctx, opts.Gateway.Backend.Dispatch, func(err error) { result = errors.Join(result, err) })
		return emitValue(opts, nil, result)
	}
	op := ports.Operation(argv[0])
	if _, workbench := catalog.WorkbenchFields[op]; !workbench && !catalog.Collaboration(op) && !catalog.IsResourceOperation(op) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	path := fs.String("json", "-", "JSON argument file or '-' for stdin")
	if fs.Parse(argv[1:]) != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	var input io.Reader = os.Stdin
	if *path != "-" {
		file, err := os.Open(*path)
		if err != nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		defer file.Close()
		input = file
	}
	doc, err := io.ReadAll(io.LimitReader(input, (1<<20)+1))
	if err != nil || len(doc) > 1<<20 {
		return emit(opts, envelope.Fail(ports.ErrInvalidJSON, "", nil))
	}
	args, err := validate.StrictObject(doc)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if _, exists := args["request_id"]; !exists && catalog.RequiresRequestKey(op) {
		key, err := contract.NewID("request")
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		args["request_id"] = key
	}
	if catalog.IsResourceOperation(op) && c == auth.LocalCaller() && opts.Host != nil {
		if err := opts.Host.OpenProjectResources(ctx); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	return emit(opts, opts.Gateway.Call(ctx, c, op, args))
}

func projectPrincipal(ctx context.Context, opts Options, fs *flag.FlagSet, argv []string, repo ports.ProjectRepository, known map[ports.PrincipalID]auth.Principal) int {
	id := fs.String("id", "", "configured principal name")
	kind := fs.String("kind", "", "human or service")
	active := fs.Bool("active", true, "allow project access")
	if fs.Parse(argv) != nil || fs.NArg() != 0 || *id == "@local" || known != nil && known[ports.PrincipalID(*id)].Name == "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	admin := application.ProjectIdentityAdmin{Repository: repo}
	p := ports.ProjectPrincipal{ID: ports.PrincipalID(*id), Kind: ports.PrincipalKind(*kind), Active: *active}
	return emitValue(opts, p, admin.PutPrincipal(ctx, p))
}

func migrateLocalCollaboration(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("collaboration-schema", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	if fs.Parse(argv) != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	layout := host.LayoutFromEnv()
	if _, err := os.Stat(layout.TasksDB); err != nil {
		return emit(opts, envelope.Fail(ports.ErrLocalSchemaMismatch, "", nil))
	}
	if err := sqlite.MigrateProjects(ctx, layout.TasksDB, host.LocalProjectControl()); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	db, err := sqlite.OpenProjects(ctx, layout.TasksDB, host.LocalProjectControl(), false)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer db.Close()
	admin := application.ProjectIdentityAdmin{Repository: db}
	err = admin.PutPrincipal(ctx, ports.ProjectPrincipal{ID: "@local", Kind: ports.HumanPrincipal, Active: true})
	return emitValue(opts, map[string]int{"schema_version": ports.ProjectSchemaVersion}, err)
}

func openClusterProjects(ctx context.Context, cfg controllerConfig, service cluster.Service, scheduler cluster.Scheduler, required, readonly bool) (*application.Projects, error) {
	if cfg.Local != nil {
		if required {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		return nil, nil
	}
	repo, err := cfg.Store.OpenProjects(ctx, readonly)
	if err != nil {
		var e *ports.APIError
		if !required && errors.As(err, &e) && (e.Code == ports.ErrUnsupportedVersion || e.Code == ports.ErrClusterSchemaMismatch) {
			return nil, nil
		}
		return nil, err
	}
	native := application.NativeProjectTasks{Authorizer: service.Auth, Backend: service, Reload: host.ReloadProjectCaller(cfg.Auth), Queries: service, Commands: service}
	tasks := application.NativeTeamTasks{NativeProjectTasks: native, Parents: cfg.Store, Queries: service}
	if scheduler.Parents != nil && scheduler.Parents.Engine != nil {
		repairs := *scheduler.Parents
		repairs.Engine = repairs.Engine.WithRepairEvidence(service, service.Auth)
		tasks.Repair = repairs.GraphRepair
	}
	resources := cluster.ProjectResources{Service: service, RPC: cfg.RPC}
	return &application.Projects{Repository: repo, Tasks: native, TeamTasks: tasks, TeamAuthorization: service.Auth,
		TeamNodes: service.Nodes, ResourceAuth: service.Auth, ResourceNode: resources, ResolveAttachment: resources.ReadAttachment,
		RepositoryGrant: host.ProjectRepositoryGrant(cfg.Auth)}, nil
}

func bindProjectBackend(gw *gateway.Gateway, app *application.Projects) {
	gw.Backend.ProjectCommands = app
	gw.Backend.ProjectQueries = app
	gw.Backend.Workbench = app
	gw.Backend.Resources = app
	gw.Backend.Automation = app
	gw.Backend.Dispatch = app
	gw.Backend.Identity = app
}

func runClusterCollaboration(ctx context.Context, opts Options, argv []string) int {
	if len(argv) < 3 || argv[0] != "--config" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	cfg, err := loadController(ctx, argv[1])
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer cfg.close()
	if cfg.Local != nil {
		return emit(opts, envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
	}
	action, rest := argv[2], argv[3:]
	if action == "migrate" {
		if len(rest) != 0 {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		return emitValue(opts, map[string]int{"schema_version": ports.ProjectSchemaVersion}, cfg.Store.MigrateProjects(ctx))
	}
	if action == "principal" {
		repo, err := cfg.Store.OpenProjects(ctx, false)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		fs := flag.NewFlagSet(action, flag.ContinueOnError)
		fs.SetOutput(opts.Err)
		return projectPrincipal(ctx, opts, fs, rest, repo, cfg.Auth.Principals)
	}
	owner, err := contract.NewID("controller")
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	service, scheduler, err := cluster.NewController(cfg.Store, cfg.Store, cfg.Store, cfg.RPC, cfg.Grants, ports.OwnerID(owner), cfg.Lease, min(15*time.Second, cfg.Lease/2))
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	service.ProtectedValues = cfg.Secrets
	service.ActionPolicy, err = host.ReadActionPolicy(host.LayoutFromEnv())
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	projects, err := openClusterProjects(ctx, cfg, service, scheduler, true, false)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	principal, ok := cfg.Auth.Principals[cfg.Auth.StdioPrincipal]
	if !ok {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	if err := cfg.Store.EnsureLifecycle(ctx); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	opts.Gateway = &gateway.Gateway{Backend: gateway.Backend{Authorizer: service.Auth, Ingress: cfg.Store}}
	bindProjectBackend(opts.Gateway, projects)
	c := auth.NetworkCaller(principal, ports.OriginCLI, ports.ClusterAuthority)
	return runCollaboration(auth.WithPrincipal(ctx, principal), opts, c, argv[2:])
}

func startProjectDispatch(ctx context.Context, opts Options, a ports.ProjectDispatchService) func() {
	if a == nil {
		return func() {}
	}
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		host.RunProjectDispatch(worker, a, func(err error) { _, _ = fmt.Fprintln(opts.Err, envelope.FromError(err).Error.Code) })
	}()
	return func() { cancel(); <-done }
}
