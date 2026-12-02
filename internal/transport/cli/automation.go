package cli

import (
	"context"
	"flag"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func readHistoricalControl(path string) (string, error) {
	var config map[string]any
	if err := readConfig(path, &config); err != nil {
		return "", err
	}
	id, _ := config["control_id"].(string)
	if !contract.ValidToken(id) {
		return "", contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	return id, nil
}

func runAutomation(ctx context.Context, opts Options, argv []string) int {
	bad := func() int { return emit(opts, envelope.Fail(ports.ErrUsage, "", nil)) }
	if len(argv) == 0 {
		return bad()
	}
	action := argv[0]
	op := ports.Operation(strings.ReplaceAll(action, "-", "_"))
	_, operation := catalog.HistoricalOperations[op]
	if !operation && action != "migrate" && action != "drain" && action != "disable" &&
		action != "bootstrap" && action != "principal-put" && action != "member-put" &&
		action != "issue-create" && action != "issue-assign" && action != "issue-link" && action != "issue-timeline" {
		return bad()
	}
	fs := flag.NewFlagSet("automation "+action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	config := fs.String("config", "", "Existing collaboration control configuration")
	server := fs.String("server-config", "", "Local task server config")
	controller := fs.String("cluster-config", "", "Cluster controller config")
	input := fs.String("input", "", "JSON object file")
	retain := fs.Bool("retain-unresolved", false, "Keep unresolved receipts when disabling collaboration writes")
	if fs.Parse(argv[1:]) != nil || fs.NArg() != 0 || *server != "" && *controller != "" || *retain && action != "disable" {
		return bad()
	}
	var control struct {
		ID string `json:"control_id"`
	}
	if *config != "" {
		// Read only the control binding. Legacy sources and credentials
		// are not opened for historical operations.
		var err error
		control.ID, err = readHistoricalControl(*config)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	c := auth.LocalCaller()
	gw := opts.Gateway
	var repos map[ports.RepoAlias]ports.Repository
	var cfg auth.Config
	var err error
	if *controller != "" {
		cc, err := loadController(ctx, *controller)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer cc.Store.Pool.Close()
		if control.ID != "" && string(cc.Store.Cluster) != control.ID {
			return emit(opts, envelope.Fail(ports.ErrBindingChanged, "", nil))
		}
		switch action {
		case "migrate":
			return emitValue(opts, nil, cc.Store.MigrateProjects(ctx))
		case "drain":
			return emitValue(opts, nil, cc.Store.DrainProjects(ctx))
		case "disable":
			return emitValue(opts, nil, cc.Store.DowngradeProjects(ctx, *retain))
		}
		if _, err := cc.Store.Health(ctx, ports.Caller{}); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if err := cc.Store.EnsureLifecycle(ctx); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		owner, err := contract.NewID("controller")
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		service, scheduler, err := cluster.NewController(cc.Store, cc.Store, cc.Store, cc.RPC, cc.Grants, ports.OwnerID(owner), cc.Lease, min(15*time.Second, cc.Lease/2))
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		service.ProtectedValues = cc.Secrets
		gw = &gateway.Gateway{Backend: gateway.Backend{Commands: service, Queries: service, Authorizer: service.Auth, Ingress: cc.Store}}
		cfg = cc.Auth
		p, ok := cfg.Principals[cfg.StdioPrincipal]
		if !ok && action != "principal-put" {
			return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
		}
		c, ctx = auth.NetworkCaller(p, ports.OriginMCP, ports.ClusterAuthority), auth.WithPrincipal(ctx, p)
		gw.Backend.Projects, err = openClusterProjects(ctx, cc, service, scheduler, true)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	} else {
		if opts.Host == nil {
			return bad()
		}
		if control.ID == "" {
			control.ID = host.LocalProjectControl()
		}
		db := opts.Host.Layout.TasksDB
		switch action {
		case "migrate":
			return emitValue(opts, nil, sqlite.MigrateProjects(ctx, db, control.ID))
		case "drain":
			return emitValue(opts, nil, sqlite.DrainProjects(ctx, db, control.ID))
		case "disable":
			return emitValue(opts, nil, sqlite.DowngradeProjects(ctx, db, control.ID, *retain))
		}
		if *server != "" {
			cfg, err = LoadServerConfig(ctx, *server)
			if err == nil {
				err = opts.Host.ConfigureLocal(cfg)
			}
			if err != nil {
				return emit(opts, envelope.FromError(err))
			}
		}
		if err := opts.Host.OpenProjects(ctx, control.ID, cfg); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		repos = opts.Host.Queries.Repos
	}
	app := gw.Backend.Projects
	var args map[string]any
	if *input != "" {
		if err := readConfig(*input, &args); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	if operation {
		return emit(opts, gw.Call(ingress.WithTransport(ctx, ingress.CLI), c, op, args))
	}
	switch action {
	case "bootstrap":
		if c == auth.LocalCaller() {
			aliases := make([]ports.RepoAlias, 0, len(repos))
			for alias := range repos {
				aliases = append(aliases, alias)
			}
			project, err := app.DefaultLocalProject(ctx, c, aliases)
			return emitValue(opts, project, err)
		}
		m, ok := args["repositories"].([]any)
		if !ok {
			return bad()
		}
		aliases := make([]ports.RepoAlias, 0, len(m))
		p, _ := auth.PrincipalFromContext(ctx)
		for _, v := range m {
			alias, ok := v.(string)
			if !ok || !p.Repos[ports.RepoAlias(alias)] {
				return bad()
			}
			aliases = append(aliases, ports.RepoAlias(alias))
		}
		name, _ := args["name"].(string)
		key, _ := args["request_id"].(string)
		ws, err := app.CreateWorkspace(ctx, c, ports.RequestKey(key), name)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		project, err := app.CreateProject(ctx, c, ports.RequestKey(key+"-project"), ws.ID, name, aliases)
		return emitValue(opts, project, err)
	case "principal-put":
		var q ports.ProjectPrincipal
		if err := readConfig(*input, &q); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		return emitValue(opts, q, (application.ProjectIdentityAdmin{Repository: app.Repository}).PutPrincipal(ctx, q))
	case "member-put":
		var q struct {
			Key    ports.RequestKey        `json:"request_id"`
			Member ports.ProjectMembership `json:"member"`
		}
		if err := readConfig(*input, &q); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		m, err := app.SetProjectMember(ctx, c, q.Key, q.Member)
		return emitValue(opts, m, err)
	case "issue-create":
		var q ports.CreateIssue
		if err := readConfig(*input, &q); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		issue, err := app.CreateIssue(ctx, c, q)
		return emitValue(opts, issue, err)
	case "issue-assign":
		var q struct {
			ports.IssueMutation
			Assignee ports.PrincipalID
			Reason   string
		}
		if err := readConfig(*input, &q); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		issue, err := app.AssignIssue(ctx, c, q.IssueMutation, q.Assignee, q.Reason)
		return emitValue(opts, issue, err)
	case "issue-link":
		var q ports.LinkIssueTask
		if err := readConfig(*input, &q); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		link, err := app.LinkIssueTask(ctx, c, q)
		return emitValue(opts, link, err)
	case "issue-timeline":
		id, _ := args["issue_id"].(string)
		cursor, _ := args["cursor"].(string)
		page, err := app.IssueTimeline(ctx, c, ports.IssueID(id), cursor, 50)
		return emitValue(opts, page, err)
	}
	return bad()
}
