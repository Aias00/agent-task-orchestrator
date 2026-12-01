package cli

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"slices"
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
	"github.com/Aias00/agent-task-orchestrator/internal/vcs"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

type triggerDelegation struct {
	Publisher  ports.PrincipalID `json:"publisher"`
	Executor   ports.PrincipalID `json:"executor"`
	Repository ports.RepoAlias   `json:"repository"`
	Action     string            `json:"action"`
}

type automationConfig struct {
	Delegations []triggerDelegation                 `json:"trigger_delegations"`
	Control     string                              `json:"control_id"`
	Remotes     map[string]vcs.Remote               `json:"remotes"`
	Sources     map[string]webhook.AutomationSource `json:"sources"`
}

type automationSettings struct {
	delegations     []triggerDelegation
	control         string
	remotes         map[string]*vcs.Client
	ingress         webhook.AutomationIngress
	credentialNames []string
}

func loadAutomation(path string) (out automationSettings, err error) {
	var raw automationConfig
	if err := readConfig(path, &raw); err != nil || !contract.ValidToken(raw.Control) {
		return out, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	for _, grant := range raw.Delegations {
		if (grant.Publisher != "@local" && !contract.ValidAlias(string(grant.Publisher))) ||
			!contract.ValidAlias(string(grant.Executor)) || grant.Publisher == grant.Executor ||
			!contract.ValidAlias(string(grant.Repository)) ||
			!slices.Contains([]string{"create", "remind", "resume"}, grant.Action) {
			return out, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
	}
	out.delegations = raw.Delegations
	out.control, out.remotes = raw.Control, map[string]*vcs.Client{}
	out.ingress.Sources = map[string]webhook.AutomationSource{}
	for name, remote := range raw.Remotes {
		if !contract.ValidAlias(name) {
			return out, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
		for _, key := range []string{remote.ReadTokenEnv, remote.WriteTokenEnv} {
			if key == "" {
				continue
			}
			if !contract.ValidAlias(key) || os.Getenv(key) == "" {
				return out, contract.Error(ports.ErrInvalidServerConfig, nil)
			}
			out.credentialNames = append(out.credentialNames, key)
		}
		r, err := vcs.NewClient(remote, os.Getenv(remote.ReadTokenEnv), os.Getenv(remote.WriteTokenEnv))
		if err != nil {
			return out, err
		}
		out.remotes[name] = r
	}
	for name, source := range raw.Sources {
		s, err := webhook.LoadAutomationSource(name, source)
		if err != nil {
			return out, err
		}
		out.ingress.Sources[name] = s
		out.credentialNames = append(out.credentialNames, s.SecretEnv)
	}
	return out, nil
}

func (a automationSettings) wire(repo ports.ProjectRepository, gw *gateway.Gateway, cfg auth.Config) (webhook.AutomationIngress, error) {
	if repo.Control().ID != a.control {
		return a.ingress, contract.Error(ports.ErrBindingChanged, nil)
	}
	b, ok := gw.Backend.Commands.(application.NativeProjectSubmission)
	if !ok {
		return a.ingress, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	native := application.NativeProjectTasks{Backend: b, Authorizer: gw.Backend.Authorizer, Queries: gw.Backend.Queries, Commands: gw.Backend.Commands,
		Reload: func(ctx context.Context, c ports.Caller) (context.Context, error) {
			if c == auth.LocalCaller() && repo.Control().Authority == ports.LocalAuthority {
				return ctx, nil
			}
			p, ok := cfg.Principals[c.Principal]
			if !ok || p.Authority != c.Authority {
				return nil, contract.Error(ports.ErrForbidden, nil)
			}
			return auth.WithPrincipal(ctx, p), nil
		}}
	app := gw.Backend.Projects
	if app == nil {
		app = &application.Projects{Repository: repo, Tasks: native}
	} else if app.Repository.Control() != repo.Control() {
		return a.ingress, contract.Error(ports.ErrBindingChanged, nil)
	}
	app.Remotes, app.TriggerSourceCurrent = a.remotes, a.ingress.Binding
	app.TriggerGrantCurrent = func(c ports.Caller, alias ports.RepoAlias) bool {
		if c == auth.LocalCaller() && repo.Control().Authority == ports.LocalAuthority {
			return true
		}
		p, ok := cfg.Principals[c.Principal]
		return ok && p.Authority == c.Authority && p.Repos[alias] && p.Scopes[ports.ScopeControl]
	}
	app.TriggerDelegationCurrent = func(publisher, executor ports.Caller, repo ports.RepoAlias, action string) bool {
		return slices.Contains(a.delegations, triggerDelegation{Publisher: publisher.Principal, Executor: executor.Principal, Repository: repo, Action: action})
	}
	gw.Backend.Projects = app
	a.ingress.Receiver = app
	return a.ingress, nil
}

func wireLocalAutomation(ctx context.Context, opts Options, path string, cfg auth.Config) (webhook.AutomationIngress, func(), error) {
	var empty webhook.AutomationIngress
	if path == "" {
		return empty, func() {}, nil
	}
	if opts.Host == nil || opts.Host.App == nil || opts.Host.App.NodeStore {
		return empty, nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	a, err := loadAutomation(path)
	if err != nil {
		return empty, nil, err
	}
	opts.Host.ProtectCredentials(a.credentialNames)
	repo, err := sqlite.OpenProjects(ctx, opts.Host.Layout.TasksDB, a.control, false)
	if err != nil {
		return empty, nil, err
	}
	ingress, err := a.wire(repo, opts.Gateway, cfg)
	if err != nil {
		_ = repo.Close()
		return empty, nil, err
	}
	return ingress, func() { _ = repo.Close() }, nil
}

func wireClusterAutomation(ctx context.Context, path string, cfg controllerConfig, gw *gateway.Gateway) (webhook.AutomationIngress, error) {
	var empty webhook.AutomationIngress
	if path == "" {
		return empty, nil
	}
	a, err := loadAutomation(path)
	if err != nil {
		return empty, err
	}
	repo, err := cfg.Store.OpenProjects(ctx, false)
	if err != nil {
		return empty, err
	}
	return a.wire(repo, gw, cfg.Auth)
}

func automationWorker(ctx context.Context, opts Options, gw *gateway.Gateway) func() {
	app := gw.Backend.Projects
	if app == nil {
		return func() {}
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for run.Err() == nil {
			if err := app.AdvanceTriggers(run); err != nil && run.Err() == nil {
				code := envelope.FromError(err).Error.Code
				if code != ports.ErrRuntimeDraining {
					_, _ = fmt.Fprintln(opts.Err, code)
				}
			}
			select {
			case <-run.Done():
			case <-tick.C:
			}
		}
	}()
	return func() { stop(); <-done }
}

func runAutomation(ctx context.Context, opts Options, argv []string) int {
	bad := func() int { return emit(opts, envelope.Fail(ports.ErrUsage, "", nil)) }
	if len(argv) == 0 {
		return bad()
	}
	action := argv[0]
	op := ports.Operation(strings.ReplaceAll(action, "-", "_"))
	_, operation := catalog.AutomationOperations[op]
	if !operation && action != "migrate" && action != "drain" && action != "disable" && action != "serve-webhooks" &&
		action != "advance" && action != "bootstrap" && action != "principal-put" && action != "member-put" &&
		action != "issue-create" && action != "issue-assign" && action != "issue-link" && action != "issue-timeline" {
		return bad()
	}
	fs := flag.NewFlagSet("automation "+action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	config := fs.String("config", "", "Automation config file")
	server := fs.String("server-config", "", "Local task server config")
	controller := fs.String("cluster-config", "", "Cluster controller config")
	input := fs.String("input", "", "JSON object file")
	listen := fs.String("listen", "127.0.0.1:8789", "Webhook loopback address")
	retain := fs.Bool("retain-unresolved", false, "Keep unresolved receipts when disabling collaboration writes")
	if fs.Parse(argv[1:]) != nil || fs.NArg() != 0 || *config == "" || *server != "" && *controller != "" || *retain && action != "disable" {
		return bad()
	}
	a, err := loadAutomation(*config)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	c := auth.LocalCaller()
	gw := opts.Gateway
	var ingress webhook.AutomationIngress
	var repos map[ports.RepoAlias]ports.Repository
	var cfg auth.Config
	if *controller != "" {
		cc, err := loadController(ctx, *controller)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer cc.Store.Pool.Close()
		if string(cc.Store.Cluster) != a.control {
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
		owner, err := contract.NewID("controller")
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		service, _, err := cluster.NewController(cc.Store, cc.Store, cc.Store, cc.RPC, cc.Grants, ports.OwnerID(owner), cc.Lease, min(15*time.Second, cc.Lease/2))
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		service.ProtectedValues = cc.Secrets
		gw = &gateway.Gateway{Backend: gateway.Backend{Commands: service, Queries: service, Authorizer: service.Auth}}
		cfg = cc.Auth
		p, ok := cfg.Principals[cfg.StdioPrincipal]
		if !ok && action != "advance" && action != "serve-webhooks" && action != "principal-put" {
			return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
		}
		c, ctx = auth.NetworkCaller(p, ports.OriginMCP, ports.ClusterAuthority), auth.WithPrincipal(ctx, p)
		repo, err := cc.Store.OpenProjects(ctx, false)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		ingress, err = a.wire(repo, gw, cfg)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	} else {
		if opts.Host == nil {
			return bad()
		}
		db := opts.Host.Layout.TasksDB
		switch action {
		case "migrate":
			return emitValue(opts, nil, sqlite.MigrateProjects(ctx, db, a.control))
		case "drain":
			return emitValue(opts, nil, sqlite.DrainProjects(ctx, db, a.control))
		case "disable":
			return emitValue(opts, nil, sqlite.DowngradeProjects(ctx, db, a.control, *retain))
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
		var closeRepo func()
		ingress, closeRepo, err = wireLocalAutomation(ctx, opts, *config, cfg)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer closeRepo()
		repos = opts.Host.Queries.Repos
	}
	app := gw.Backend.Projects
	switch action {
	case "advance":
		return emitValue(opts, nil, app.AdvanceTriggers(ctx))
	case "serve-webhooks":
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return bad()
		}
		stop := automationWorker(ctx, opts, gw)
		defer stop()
		return serveRole(ctx, opts, *listen, "", "", "", ingress)
	}
	var args map[string]any
	if *input != "" {
		if err := readConfig(*input, &args); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	if operation {
		return emit(opts, gw.Call(ctx, c, op, args))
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
