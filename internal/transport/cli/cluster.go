package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	nethttp "net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func bootstrapController(ctx context.Context, cfg controllerConfig) (cluster.Service, cluster.Scheduler, error) {
	return startController(ctx, cfg, true)
}
func startController(ctx context.Context, cfg controllerConfig, initialize bool) (cluster.Service, cluster.Scheduler, error) {
	if cfg.Local != nil {
		if err := cfg.Local.Open(ctx); err != nil {
			return cluster.Service{}, cluster.Scheduler{}, err
		}
	} else {
		if _, err := cfg.Store.Health(ctx, ports.Caller{}); err != nil {
			return cluster.Service{}, cluster.Scheduler{}, err
		}
		if initialize {
			if err := cfg.Store.EnsureLifecycle(ctx); err != nil {
				return cluster.Service{}, cluster.Scheduler{}, err
			}
		}
	}
	owner, err := contract.NewID("controller")
	if err != nil {
		return cluster.Service{}, cluster.Scheduler{}, err
	}
	service, scheduler, err := cluster.NewController(cfg.Authority, cfg.Authority, cfg.Authority, cfg.RPC, cfg.Grants, ports.OwnerID(owner), cfg.Lease, min(15*time.Second, cfg.Lease/2))
	if err != nil {
		return service, scheduler, err
	}
	service.ProtectedValues = cfg.Secrets
	service.ActionPolicy, err = host.ReadActionPolicy(host.LayoutFromEnv())
	return service, scheduler, err
}

func boolArgumentFlag(fs *flag.FlagSet, args map[string]any, name, usage string) {
	fs.BoolFunc(strings.ReplaceAll(name, "_", "-"), usage, func(value string) error {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return err
		}
		args[name] = parsed
		return nil
	})
}

// The ordinary command tree accepts the deployment's existing controller
// file. Detect it before desktop initialization, including on node/config
// failures. An explicitly selected deployment is never retried locally.
func controllerArgs(argv []string) ([]string, bool) {
	if len(argv) < 2 {
		return nil, false
	}
	action, rest := argv[0], argv[1:]
	if action == "cluster" || action == "node" {
		return nil, false
	}
	if action == "project" || action == "agent" {
		action, rest = rest[0], rest[1:]
	}
	if len(rest) == 0 {
		return nil, false
	}
	switch action {
	case "run":
		action = "submit"
	case "reviewer":
		action = "set-reviewer"
	}
	op := mapCommand(action)
	if _, ok := catalog.LocalOperations[op]; !ok && action != "mcp" && action != "serve" {
		return nil, false
	}
	var path string
	var selected bool
	for i, arg := range rest {
		key, value, assigned := strings.Cut(arg, "=")
		if key == "--config" || key == "-config" {
			if !assigned && i+1 < len(rest) {
				value = rest[i+1]
			}
			if selected || value == "" {
				return []string{action, "--config="}, true
			}
			selected, path = true, value
		}
	}
	if path == "" {
		return nil, false
	}
	// Standalone listener files and local status/list --config already use this flag.
	// File classification never infers an endpoint from a repository path.
	if action == "status" || action == "list" || action == "serve" || action == "mcp" {
		var fields map[string]any
		if readConfig(path, &fields) != nil || fields["cluster_id"] == nil {
			return nil, false
		}
	}
	out := []string{action}
	if len(rest) != 0 && contract.ValidID(rest[0], "task") {
		out = append(out, "--task-id", rest[0])
		rest = rest[1:]
	}
	return append(out, rest...), true
}

// Qualified historical controller invocations keep their original policy.
// Without a file, only task verbs are aliases of this enrolled deployment.
func runDeploymentAlias(ctx context.Context, opts Options, op ports.Operation, args map[string]any, argv []string, overview, internal, controller, wakePreflight bool) int {
	if _, ok := catalog.LocalOperations[op]; !ok || opts.Gateway.Backend.OpenTasks == nil && !host.LayoutFromEnv().Embedded() || internal {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if controller {
		return localControllerInbox(ctx, opts, "", "", args)
	}
	if wakePreflight {
		return localControllerWake(ctx, opts, args)
	}
	if opts.Host == nil {
		s, err := host.Bootstrap(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer s.Close()
		opts.Host, opts.Gateway = s, s.Gateway
	}
	if opts.Gateway.Backend.OpenTasks == nil {
		return emit(opts, envelope.Fail(ports.ErrClusterUnavailable, "", nil))
	}
	if op == ports.OpTrace {
		return traceFlags(ctx, opts, argv)
	}
	if path, ok := args["spec"].(string); ok {
		if op != ports.OpSubmit && op != ports.OpValidate {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		verb := "validate"
		if op == ports.OpSubmit {
			verb = "submit"
		}
		fields := []string{"--spec", path}
		for _, key := range []string{"node", "repo", "request_id"} {
			if v, ok := args[key].(string); ok {
				if key == "repo" && !strings.HasPrefix(v, "@") {
					v = "@" + v
				}
				fields = append(fields, "--"+strings.ReplaceAll(key, "_", "-"), v)
				delete(args, key)
			}
		}
		if len(args) != 1 {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		return localSpec(ctx, opts, fields, verb == "submit")
	}
	if overview {
		args["overview"] = true
	}
	return emitTaskStatus(opts, opts.Gateway.Call(ctx, auth.LocalCaller(), op, args), overview, true)
}

func runCluster(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	action := argv[0]
	if action == "successor" && len(argv) == 2 && (argv[1] == "--help" || argv[1] == "-h") {
		fmt.Fprintln(opts.Out, successorUsage)
		return 0
	}
	if action == "collaborate" {
		return runClusterCollaboration(ctx, opts, argv[1:])
	}
	fs := flag.NewFlagSet("cluster "+action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var config string
	controlSelector(fs, "config", "controller file", &config)
	address := fs.String("host", "127.0.0.1", "")
	port := fs.String("port", "8788", "")
	cert := fs.String("tls-cert", "", "")
	key := fs.String("tls-key", "", "")
	uds := fs.String("uds", "", "")
	stdio := fs.Bool("stdio", false, "")
	parentNotices := fs.Bool("parent-notifications", false, "deliver parent status summaries and exceptions from this controller host")
	confirm := fs.Bool("confirm", false, "")

	jsonArgs := fs.String("args", "{}", "collaboration arguments as JSON or @file")
	expected := fs.String("expected-policy-sha256", "", "")
	var full, internal bool
	var ingressID, source string
	var basePath, dist *string
	if action == "serve" {
		basePath = httpBasePathFlag(fs)
		dist = fs.String("execution-board-dist", "", "override the bundled execution board with a Vite release directory")
	}
	if action == "trace" {
		fs.BoolVar(&full, "full", false, "")
		fs.BoolVar(&internal, "internal", false, "")
		fs.StringVar(&ingressID, "ingress", "", "")
		fs.StringVar(&source, "source", "", "")
	}
	var aggregate, controller bool
	if action == "inbox" {
		fs.BoolVar(&aggregate, "aggregate", false, "read authorized action items across tasks")
		controllerInboxFlagSet(fs, &controller)
	}
	op := ports.Operation(strings.ReplaceAll(action, "-", "_"))
	projectOperation := catalog.WorkbenchOperation(op)
	var overview, diagnosis, wakePreflight bool
	if op == ports.OpStatus {
		fs.BoolVar(&wakePreflight, "controller-wake", false, "sample the original controller route on this host")
		fs.BoolVar(&diagnosis, "diagnosis", false, "Read stall diagnosis and takeover brief")
		fs.BoolVar(&overview, "overview", false, "Show a compact execution overview")
	}
	if action != "successor" && action != "project-migrate" && action != "serve" && action != "mcp" && action != "init" && action != "migrate" && action != "configure" && action != "scheduler" {
		if _, ok := catalog.Metadata(op); !ok {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
	}
	args := map[string]any{}
	for _, name := range []string{"repo", "spec", "node", "task_id", "child_task_id", "parent_task_id", "cursor", "limit",
		"request_id", "run_id", "recovery_token", "evidence_sha256", "question_id", "answer", "occurrence_id", "consumer", "receipt_id", "follow_through", "mode", "text",
		"product_id", "generation", "input_sha256", "commit", "group_id", "review_id", "member_id", "preview_mode", "preview_cache", "left", "right", "base_oid", "section", "review_section", "artifact_id", "offset",
		"kind", "question", "reason", "continuation", "purpose_ref", "model", "effort", "evidence",
		"trace_version", "event_id", "attempt", "page_cursor", "source_instance", "check_id", "wait_seconds", "withdraw_input_id", "supersedes_input_id"} {
		name := name
		fs.Func(strings.ReplaceAll(name, "_", "-"), "", func(v string) error {
			if args[name] != nil {
				return contract.Error(ports.ErrUsage, nil)
			}
			args[name] = v
			return nil
		})
	}
	workerVersionFlags(fs, op, args, true)
	if op == ports.OpRepositoryProvision {
		fs.Func("remote", "Credential-free Git clone URL", func(v string) error { args["remote"] = v; return nil })
	}
	if op == ports.OpInputAdd {
		fs.Func("source-ref", "JSON task input source reference", func(value string) error {
			source, err := validate.StrictObject([]byte(value))
			if err != nil {
				return err
			}
			args["source_ref"] = source
			return nil
		})
		fs.Func("materials", "", func(value string) error {
			refs, err := parseMaterials(value)
			if err != nil {
				return err
			}
			args["materials"] = refs
			return nil
		})
	}
	if op == ports.OpStatus {
		fs.Func("command-cursor", "", func(v string) error { args["command_cursor"] = v; return nil })
		fs.Func("command-limit", "", func(v string) error { args["command_limit"] = v; return nil })
	}
	for _, name := range []string{"check_history", "stat", "checks_only", "details"} {
		boolArgumentFlag(fs, args, name, "")
	}
	if op == ports.OpSetReviewer {
		fs.Func("reviewer-id", "reviewer member ID", func(value string) error {
			if args["member_id"] != nil {
				return contract.Error(ports.ErrUsage, nil)
			}
			args["member_id"] = value
			return nil
		})
	}
	if op == ports.OpLand {
		boolArgumentFlag(fs, args, "force_review", "Land a stopped or blocked product with passing command checks")
		boolArgumentFlag(fs, args, "push", "Push the landed branch to origin")
	}
	if fs.Parse(argv[1:]) != nil ||
		action == "successor" && (fs.NArg() != 2 || fs.NFlag() != 1) ||
		action != "successor" && fs.NArg() != 0 ||
		*parentNotices && action != "scheduler" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if wakePreflight && (diagnosis || overview) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if diagnosis {
		if overview || args["section"] != nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		op = ports.OpEvidence
		args["section"] = string(ports.EvidenceStallDiagnosis)
	}
	if action == "serve" {
		if err := validateServeUnixFlags(fs); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	if op == ports.OpCleanup || op == ports.OpWorkerVersionUpgrade {
		args["confirm"] = *confirm
	}
	if controller && !aggregate {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Use inbox --aggregate --controller.", nil))
	}
	if aggregate {
		op = ports.OpActionItems
	}
	if config == "" {
		for _, name := range []string{"config", "parent-notifications", "host", "port", "stdio", "tls-cert", "tls-key", "uds", "args", "expected-policy-sha256"} {
			if visitedFlag(fs, name) {
				return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
			}
		}
		if visitedFlag(fs, "confirm") && op != ports.OpCleanup {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		return runDeploymentAlias(ctx, opts, op, args, argv[1:], overview, internal, controller, wakePreflight)
	}
	cfg, err := loadController(ctx, config)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer cfg.close()
	if cfg.Local != nil && (action == "project-migrate" || action == "migrate" || action == "configure") {
		return emit(opts, envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
	}
	if action == "project-migrate" {
		if !*confirm {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		if err := cfg.Store.MigrateProjects(ctx); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		repo, err := cfg.Store.OpenProjects(ctx, false)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		return emitValue(opts, map[string]int{"schema_version": ports.ProjectSchemaVersion}, host.EnrollProjects(ctx, repo, cfg.Auth))
	}
	switch action {
	case "init":
		report, err := cfg.Authority.Initialize(ctx)
		return emitValue(opts, report, err)
	case "migrate":
		report, err := cfg.Store.Migrate(ctx, *confirm)
		return emitValue(opts, report, err)
	case "configure":
		report, err := cfg.Store.Configure(ctx, ports.SHA256(*expected), *confirm)
		return emitValue(opts, report, err)
	}
	if op == catalog.IssueTaskRead {
		args, err = workbenchJSON(*jsonArgs)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	issuePreview := op == catalog.IssueTaskRead && args["section"] == string(ports.EvidenceMergePreview)
	diagnosticRead := wakePreflight || action == "successor" && fs.Arg(0) != "create" || issuePreview || op == ports.OpEvidence && (args["section"] == string(ports.EvidenceStallDiagnosis) || args["section"] == string(ports.EvidenceMergePreview))
	service, scheduler, err := startController(ctx, cfg, !diagnosticRead && !controller)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if cfg.Local != nil && (action == "serve" || action == "scheduler") {
		lease, err := cfg.Local.LockRole(ctx, action)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer lease.Release()
	}
	var store *auth.ConfigStore
	if action == "serve" {
		store = auth.NewConfigStore(cfg.Auth)
		service.CurrentProtectedValues = func() []string { return store.Current().ProtectedTokens() }
	}
	service.ParentNoticePolicy = host.LayoutFromEnv().ParentNotificationPolicy
	var journal ports.IngressStore
	if !wakePreflight {
		journal = cfg.ingress()
	}
	gw := host.NewClusterGateway(service, cfg.Auth.InsightPricing, journal)
	if wakePreflight {
		// Fence the full response against policy changes during node or queue I/O.
		gw.Backend.CheckTaskSession = func(ctx context.Context) error {
			if cfg.Local != nil {
				return cfg.Local.CheckSession(ctx)
			}
			_, err := cfg.Store.Health(ctx, ports.Caller{})
			return err
		}
	}
	if !controller && (!diagnosticRead || issuePreview) {
		projects, err := openClusterProjects(ctx, cfg, service, scheduler, false, issuePreview)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if projects != nil {
			bindProjectBackend(gw, projects)
		}
		if store != nil && projects != nil {
			wireProjectConfigReload(projects, store)
		}
	}
	principal := cfg.Auth.Principals[cfg.Auth.StdioPrincipal]
	switch action {
	case "serve":
		return runClusterHTTP(ctx, opts, cfg, gw, store, config, *basePath, *dist, netJoin(*address, *port), *uds, *cert, *key)
	case "mcp":
		if !*stdio || principal.Name == "" {
			return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
		}
		defer startProjectDispatch(ctx, opts, gw.Backend.Dispatch)()
		if err = mcpbridge.RunStdio(auth.WithConfig(ctx, cfg.Auth), gw, principal, true); err != nil && ctx.Err() == nil {
			return envelope.ExitCode(ports.ErrInternal)
		}
		return 0
	case "scheduler":
		return runClusterScheduler(ctx, opts, cfg, gw, service, scheduler, config, *parentNotices)
	}
	if principal.Name == "" {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	caller := auth.NetworkCaller(principal, ports.OriginCLI, ports.ClusterAuthority)
	ctx = auth.WithPrincipal(auth.WithConfig(ctx, cfg.Auth), principal)
	if controller {
		if !principal.HasScope(op) || args["consumer"] != nil && !principal.HasScope(ports.OpReceipts) {
			return emit(opts, envelope.Fail(ports.ErrForbidden, "", nil))
		}
		opts.Gateway = gw
		return controllerInbox(ctx, opts, caller, args, "")
	}
	if action == "successor" {
		req, err := readSuccessorRequest(fs.Arg(1))
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		service.Origin = host.SubmissionOrigin
		return invokeSuccessor(ctx, opts, service, caller, fs.Arg(0), req)
	}
	if action == "trace" && (full || ingressID != "" || source != "" || internal || (args["run_id"] != nil && args["trace_version"] == nil && args["page_cursor"] == nil && args["event_id"] == nil && args["source_instance"] == nil)) {
		query := traceOptions{Ingress: ingressID, Source: source, Limit: 50}
		query.Task, _ = args["task_id"].(string)
		query.Run, _ = args["run_id"].(string)
		for name := range args {
			switch name {
			case "task_id", "run_id":
			case "consumer":
				query.Consumer = args[name].(string)
			case "cursor":
				query.Cursor, err = strconv.ParseInt(args[name].(string), 10, 64)
			case "limit":
				query.Limit, err = strconv.Atoi(args[name].(string))
			default:
				return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
			}
			if err != nil {
				return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
			}
		}
		return emit(opts, lifecycle(ctx, gw, caller, query, internal))
	}
	var argsErr error
	if projectOperation && op != catalog.IssueTaskRead {
		args, argsErr = workbenchJSON(*jsonArgs)
	}
	ctx = ingress.WithEvidenceSection(ctx, op, args["section"])
	ctx, attempt := ingress.Start(ctx, gw.Backend.Ingress, caller, ingress.CLI, op)
	finish := func(res envelope.Result) int {
		return emitTaskStatus(opts, ingress.Finish(ctx, gw.Backend.Ingress, attempt, res), overview, true)
	}
	if argsErr != nil {
		return finish(envelope.FromError(argsErr))
	}
	if path, ok := args["spec"].(string); ok && !projectOperation {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return finish(envelope.Fail(ports.ErrInvalidSpec, "", nil))
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return finish(envelope.Fail(ports.ErrInvalidSpec, "", nil))
		}
		if repo, ok := args["repo"].(string); ok {
			args["repo"] = strings.TrimPrefix(repo, "@")
		}
		args["spec"], err = validate.StrictObject(raw)
		if err != nil {
			return finish(envelope.FromError(err))
		}
	}
	if !principal.HasScope(op) {
		return finish(envelope.Fail(ports.ErrForbidden, "", nil))
	}
	if catalog.RequiresRequestKey(op) && args["request_id"] == nil {
		key, err := contract.NewID("request")
		if err != nil {
			return finish(envelope.FromError(err))
		}
		args["request_id"] = key
	}
	service.Origin = host.SubmissionOrigin
	gw.Backend.PreviewOrigin = host.SubmissionOrigin
	gw.Backend.Commands = service
	gw.Backend.Queries = service
	if overview {
		args["overview"] = true
	}
	if op == ports.OpStatus {
		for _, key := range []string{"command_cursor", "command_limit"} {
			if value, ok := args[key].(string); ok {
				args[key] = json.Number(value)
			}
		}
	}
	if op == ports.OpTrace || op == ports.OpEvidence && args["section"] == "trace" {
		for _, key := range []string{"cursor", "limit"} {
			if value, ok := args[key].(string); ok {
				args[key] = json.Number(value)
			}
		}
	}
	if wakePreflight {
		opts.Gateway = gw
		return finish(controllerWakeStatus(ctx, opts, caller, args))
	}
	return finish(gw.Call(ctx, caller, op, args))
}

func clusterServeHandler(backend cluster.NodeAuthorityBackend, endpoints map[ports.NodeID]cluster.NodeEndpoint, store *auth.ConfigStore, api nethttp.Handler, basePath string, grants ...cluster.Grants) (nethttp.Handler, *cluster.NodeProxyHandler, error) {
	normalized, err := http.NormalizeBasePath(basePath)
	if err != nil {
		return nil, nil, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	nodeTokens := make(map[ports.NodeID]string, len(endpoints))
	for id, ep := range endpoints {
		nodeTokens[id] = ep.Token
	}
	var budgetGrants *cluster.Grants
	if len(grants) == 1 {
		budgetGrants = &grants[0]
	}
	proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{
		BudgetGrants: budgetGrants,
		Backend:      backend,
		NodeTokens:   nodeTokens,
		PolicySource: func() (map[string]bool, int64) {
			current := store.Current()
			return current.AllowedHosts, current.MaxBodyBytes
		},
	})
	if err != nil {
		return nil, nil, err
	}
	return mountNodeAuthority(proxy, api, normalized), proxy, nil
}

func mountNodeAuthority(proxy *cluster.NodeProxyHandler, api nethttp.Handler, normalized string) nethttp.Handler {
	prefixed := nethttp.Handler(proxy)
	if normalized != "" {
		prefixed = nethttp.StripPrefix(normalized, proxy)
	}
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.URL.Path == cluster.NodeAuthorityPath {
			proxy.ServeHTTP(w, r)
			return
		}
		if normalized != "" && r.URL.Path == normalized+cluster.NodeAuthorityPath {
			prefixed.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

func runClusterHTTP(ctx context.Context, opts Options, cfg controllerConfig, gw *gateway.Gateway, store *auth.ConfigStore,
	config, basePath, dist, address, uds, cert, key string) int {
	assets, closeAssets, err := loadExecutionBoardRelease(dist)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeAssets()
	defer startProjectDispatch(ctx, opts, gw.Backend.Dispatch)()
	defer startBoardNotificationOutbox(ctx, opts, gw, store)()
	var browserRevocationPath string
	if stateRoot := host.LayoutFromEnv().StateRoot; stateRoot != "" {
		browserRevocationPath = filepath.Join(stateRoot, "browser-revocations.json")
	}
	api := (&http.Service{
		Gateway: gw, ConfigSource: store.Current, Ops: catalog.ServerOperations(ports.ClusterAuthority, false),
		MCPPath: "/mcp", Cluster: true, BasePath: basePath, Role: "cluster", ExecutionBoardAssets: assets,
		TrustUnixSocketProxy:  uds != "",
		BrowserRevocationPath: browserRevocationPath,
	}).NewHandler()
	h, proxy, err := clusterServeHandler(cfg.nodeBackend(), cfg.RPC.Endpoints, store, api, basePath, cluster.Grants{Authority: cfg.Authority, Principals: cfg.Grants})
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	stopProxy := make(chan struct{})
	proxyDone := make(chan struct{})
	go func() {
		defer close(proxyDone)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = proxy.Shutdown(shutdown)
			cancel()
		case <-stopProxy:
		}
	}()
	defer func() {
		close(stopProxy)
		<-proxyDone
		_ = proxy.Close()
	}()
	defer watchConfigReload(ctx, opts.Err, store, func(ctx context.Context) (auth.Config, error) {
		return reloadCluster(ctx, config, cfg)
	})()
	return serveRole(ctx, opts, address, uds, cert, key, h)
}

func runClusterScheduler(ctx context.Context, opts Options, cfg controllerConfig, gw *gateway.Gateway,
	service cluster.Service, scheduler cluster.Scheduler, config string, parentNotices bool) int {
	stopProjects := startProjectDispatch(ctx, opts, gw.Backend.Dispatch)
	defer stopProjects()
	// The scheduler also holds a pinned authority handle when its queue
	// consumer is disabled. Join the same revision as the API listener.
	notificationConfig := auth.NewConfigStore(cfg.Auth)
	defer watchConfigReload(ctx, opts.Err, notificationConfig, func(ctx context.Context) (auth.Config, error) {
		return reloadCluster(ctx, config, cfg)
	})()
	if parentNotices {
		layout := host.LayoutFromEnv()
		fault := func(code ports.ErrorCode) { _, _ = fmt.Fprintln(opts.Err, code) }
		run := layout.ClusterParentObserver(cfg.Authority, fault, service.ParentActivity)
		pollBoard := layout.BoardCodexPoll(gw, notificationConfig.Current, fault)
		release, err := cfg.Authority.AcquireParentObserver(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer release()
		observe, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			boardDone := make(chan struct{})
			go func() {
				defer close(boardDone)
				observer.RunBoardCodex(observe, pollBoard)
			}()
			run(observe)
			<-boardDone
		}()
		defer func() {
			stop()
			<-done
		}()
	}
	err := scheduler.Run(ctx, time.Second, func(err error) { _, _ = fmt.Fprintln(opts.Err, envelope.FromError(err).Error.Code) })
	if ctx.Err() != nil {
		return 0
	}
	return emitValue(opts, nil, err)
}
