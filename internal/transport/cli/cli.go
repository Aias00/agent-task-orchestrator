// Package cli preserves the ATO v1 command tree and JSON stdout envelope.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
)

// Options configure CLI execution and long-running listeners.
type Options struct {
	Gateway *gateway.Gateway
	Host    *host.Services
	Out     io.Writer
	Err     io.Writer
	MCPMode bool
}

// Run parses argv and either starts a listener or dispatches a single operation.
func Run(ctx context.Context, opts Options, argv []string) int {
	opts = opts.withDefaults()
	if len(argv) == 0 {
		printUsage(opts.Err)
		return envelope.ExitCode(ports.ErrUsage)
	}
	if argv[0] == "--version" || (len(argv) == 1 && argv[0] == "version") {
		_, _ = fmt.Fprintf(opts.Out, "ato %s\n", host.Version)
		return 0
	}
	switch argv[0] {
	case "--help", "-h", "help":
		printUsage(opts.Out)
		return 0
	case "agent":
		return runAgent(ctx, opts, argv[1:])
	case "serve":
		return runServe(ctx, opts, argv[1:])
	case "mcp":
		return runMCP(ctx, opts, argv[1:])
	case "automation":
		return runAutomation(ctx, opts, argv[1:])
	case "cluster":
		return runCluster(ctx, opts, argv[1:])
	case "node":
		return runNode(ctx, opts, argv[1:])
	case "run":
		return localSpec(ctx, opts, argv[1:], true)
	case "list", "status", "task-surface", "stop", "resume", "inbox", "answer", "accept", "resolve", "recover", "input-add", "input-list", "receipts", "receipt-ack":
		return runTaskCommand(ctx, opts, argv)
	case "project":
		return runProject(ctx, opts, argv[1:])
	case "system":
		return runSystem(ctx, opts, argv[1:])
	default:
		printUsage(opts.Err)
		return envelope.ExitCode(ports.ErrUsage)
	}
}

func (o Options) withDefaults() Options {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Err == nil {
		o.Err = os.Stderr
	}
	if o.Gateway == nil {
		o.Gateway = &gateway.Gateway{}
	}
	return o
}

func runTaskCommand(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet(argv[0], flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var repo, taskID, childID, requestID, questionID, answer, commit, product, inputDigest, run, recoverToken, recoverDigest, listCursor string
	var text, consumer, receipt, parentID string
	var timeout int64
	var generation int64
	var foreground, checkHistory, details bool
	var cursor, limit int64
	fs.StringVar(&repo, "repo", "", "")
	fs.StringVar(&taskID, "task-id", "", "")
	if len(argv) > 1 && !strings.HasPrefix(argv[1], "-") && argv[0] != "run" && argv[0] != "list" {
		if argv[0] == "answer" && contract.ValidID(argv[1], "request") {
			questionID = argv[1]
		} else {
			taskID = argv[1]
		}
		argv = append([]string{argv[0]}, argv[2:]...)
	}
	fs.StringVar(&childID, "child-task-id", "", "")
	fs.StringVar(&requestID, "request-id", "", "")
	fs.StringVar(&questionID, "question-id", "", "")
	fs.StringVar(&answer, "answer", "", "")
	fs.StringVar(&text, "text", "", "")
	fs.StringVar(&consumer, "consumer", "", "")
	fs.StringVar(&receipt, "receipt-id", "", "")
	fs.StringVar(&parentID, "parent-task-id", "", "")
	fs.Int64Var(&timeout, "timeout-seconds", -1, "")
	fs.StringVar(&commit, "commit", "", "")
	fs.StringVar(&product, "product-id", "", "")
	fs.StringVar(&inputDigest, "input-sha256", "", "")
	fs.StringVar(&run, "run-id", "", "")
	fs.StringVar(&recoverToken, "recovery-token", "", "")
	fs.StringVar(&recoverDigest, "evidence-sha256", "", "")
	fs.Int64Var(&generation, "generation", -1, "")
	fs.BoolVar(&foreground, "foreground", false, "")
	fs.BoolVar(&checkHistory, "check-history", false, "")
	fs.BoolVar(&details, "details", false, "show questions and input receipts")
	if argv[0] == "list" {
		fs.StringVar(&listCursor, "cursor", "", "")
	} else {
		fs.Int64Var(&cursor, "cursor", 0, "")
	}
	fs.Int64Var(&limit, "limit", 0, "")
	if err := fs.Parse(argv[1:]); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	op := mapCommand(argv[0])
	args := map[string]any{}
	if repo != "" {
		if op != ports.OpList {
			args["repo"] = repo
		} else if alias, ok := strings.CutPrefix(repo, "@"); ok {
			if alias == "" {
				return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
			}
			args["repo"] = alias
		} else {
			args["local_repo_path"] = repo
		}
	}
	if taskID != "" {
		args["task_id"] = taskID
	}
	if childID != "" {
		args["child_task_id"] = childID
	}
	if requestID != "" {
		args["request_id"] = requestID
	}
	if questionID != "" {
		args["question_id"] = questionID
	}
	if answer != "" {
		args["answer"] = answer
	}
	if commit != "" {
		args["commit"] = commit
	}
	for key, value := range map[string]string{"text": text, "consumer": consumer, "receipt_id": receipt, "parent_task_id": parentID, "product_id": product, "input_sha256": inputDigest, "run_id": run, "recovery_token": recoverToken, "evidence_sha256": recoverDigest} {
		if value != "" {
			args[key] = value
		}
	}
	if timeout != -1 {
		args["timeout_seconds"] = timeout
	}
	if generation >= 0 {
		args["generation"] = generation
	}
	if listCursor != "" {
		args["cursor"] = listCursor
	}
	if details {
		args["details"] = true
	}
	if checkHistory {
		args["check_history"] = true
	}
	if cursor != 0 {
		args["cursor"] = cursor
	}
	if op == ports.OpInbox {
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "limit" {
				args["limit"] = limit
			}
		})
	} else if limit != 0 {
		args["limit"] = limit
	}
	if foreground {
		args["foreground"] = true
	}
	if requestID == "" && catalog.Mutations[op] {
		key, err := contract.NewID("request")
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		args["request_id"] = key
	}
	caller := auth.LocalCaller()
	res := opts.Gateway.Call(ctx, caller, op, args)
	return emit(opts, res)
}

func mapCommand(name string) ports.Operation {
	switch name {
	case "input-add", "input-list", "receipt-ack", "task-surface":
		return ports.Operation(strings.ReplaceAll(name, "-", "_"))
	case "run":
		return ports.OpSubmit
	case "list":
		return ports.OpList
	case "status":
		return ports.OpStatus
	case "stop":
		return ports.OpStop
	case "resume":
		return ports.OpResume
	case "inbox":
		return ports.OpInbox
	case "answer":
		return ports.OpAnswer
	case "accept":
		return ports.OpAccept
	case "resolve":
		return ports.OpResolve
	case "recover":
		return ports.OpRecover
	default:
		return ports.Operation(name)
	}
}

func runProject(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	switch argv[0] {
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
<<<<<<< bbd0ebabc83b09800f53b15acfecbe08060ae62f
	case "migrate":
		return migrateWorkbench(ctx, opts, argv[1:])
	case "call":
		return callWorkbench(ctx, opts, argv[1:])
=======
	case "resources":
		return runProjectResources(ctx, opts, argv[1:])
>>>>>>> e7e2582090a048d7866f24414cd3dda3fa384a53
=======
	case "collaborate":
		return runCollaboration(ctx, opts, auth.LocalCaller(), argv[1:])
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
	case "validate":
		return localSpec(ctx, opts, argv[1:], false)
	case "recheck", "cleanup":
		return runProjectControl(ctx, opts, argv)
	case "trace":
		return runTaskStyle(ctx, opts, ports.OpTrace, argv[1:])
	case "diff":
		return runTaskStyle(ctx, opts, ports.OpDiff, argv[1:])
	case "reviews":
		return runTaskStyle(ctx, opts, ports.OpReviews, argv[1:])
	case "evidence":
		return runTaskStyle(ctx, opts, ports.OpEvidence, argv[1:])
	default:
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
}

func runSystem(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	switch argv[0] {
	case "parent-scheduler":
		if len(argv) != 1 || opts.Host == nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		err := opts.Host.ServeParentScheduler(ctx, func(err error) { _, _ = fmt.Fprintln(opts.Err, envelope.FromError(err).Error.Code) })
		if ctx.Err() != nil {
			return 0
		}
		return emitValue(opts, nil, err)
	case "observer-start", "observer-stop", "observer-status", "observer-serve":
		if len(argv) != 1 || opts.Host == nil || opts.Host.Local == nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		layout := opts.Host.Layout
		switch argv[0] {
		case "observer-start":
			report, err := layout.StartObserver(ctx)
			return emitValue(opts, report, err)
		case "observer-stop":
			report, err := layout.StopObserver(ctx)
			return emitValue(opts, report, err)
		case "observer-status":
			report, err := layout.ObserverStatus(ctx)
			return emitValue(opts, report, err)
		default:
			return emitValue(opts, nil, opts.Host.ServeObserver(ctx))
		}
	case "notification-policy":
		return runNotificationPolicy(ctx, opts, argv[1:])
	case "status":
		return runSystemStatus(ctx, opts, argv[1:])
	case "runtime-status":
		res := opts.Gateway.Call(ctx, auth.LocalCaller(), ports.OpRuntimeStatus, nil)
		return emit(opts, res)
	case "drain":
		fs := flag.NewFlagSet("drain", flag.ContinueOnError)
		fs.SetOutput(opts.Err)
		var mode, requestID string
		fs.StringVar(&mode, "mode", "", "")
		fs.StringVar(&requestID, "request-id", "", "")
		if err := fs.Parse(argv[1:]); err != nil || fs.NArg() != 0 {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		if requestID == "" {
			var err error
			requestID, err = contract.NewID("request")
			if err != nil {
				return emit(opts, envelope.FromError(err))
			}
		}
		args := map[string]any{"mode": mode, "request_id": requestID}
		res := opts.Gateway.Call(ctx, auth.LocalCaller(), ports.OpRuntimeDrain, args)
		return emit(opts, res)
	default:
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
}

func runTaskStyle(ctx context.Context, opts Options, op ports.Operation, argv []string) int {
	fs := flag.NewFlagSet(string(op), flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var taskID string
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		taskID, argv = argv[0], argv[1:]
	}
	args := map[string]any{}
	if taskID != "" {
		args["task_id"] = taskID
	}
	for _, key := range []string{"task_id", "child_task_id"} {
		fs.String(strings.ReplaceAll(key, "_", "-"), "", "")
	}
	if op == ports.OpTrace || op == ports.OpReviews || op == ports.OpEvidence {
		fs.Int64("cursor", 0, "")
		fs.Int64("limit", 0, "")
	}
	if op == ports.OpReviews || op == ports.OpEvidence {
		fs.Int64("group-id", 0, "")
		fs.Int64("review-id", 0, "")
		fs.String("member-id", "", "")
		fs.String("section", "", "")
	}
	if op == ports.OpEvidence {
		fs.Bool("check-history", false, "")
		fs.String("review-section", "", "")
	}
	if op == ports.OpDiff || op == ports.OpEvidence {
		fs.Bool("stat", false, "")
	}
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	fs.Visit(func(f *flag.Flag) {
		args[strings.ReplaceAll(f.Name, "-", "_")] = f.Value.(flag.Getter).Get()
	})
	res := opts.Gateway.Call(ctx, auth.LocalCaller(), op, args)
	return emit(opts, res)
}

func runServe(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var host, port, uds, configPath, automationPath string
	fs.StringVar(&host, "host", "127.0.0.1", "")
	fs.StringVar(&port, "port", "8787", "")
	fs.StringVar(&uds, "uds", "", "")
	fs.StringVar(&configPath, "config", "", "")
	fs.StringVar(&automationPath, "automation-config", "", "")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 || opts.Host == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	cfg, err := LoadServerConfig(ctx, configPath)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if err := opts.Host.ConfigureLocal(cfg); err != nil {
		return emit(opts, envelope.FromError(err))
	}
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
	if err := openProjectResourceListener(ctx, opts); err != nil {
		return emit(opts, envelope.FromError(err))
	}
=======
	_, closeRepo, err := wireLocalAutomation(ctx, opts, automationPath, cfg)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeRepo()
	stop := automationWorker(ctx, opts, opts.Gateway)
	defer stop()
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
	svc := &http.Service{
		Config:  cfg,
		Gateway: opts.Gateway,
		Ops:     catalog.Operations(opts.Gateway.Backend.Projects != nil),
		MCPPath: "/mcp",
	}
	handler := svc.NewHandler()
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
	defer startWorkbenchWorker(ctx, opts.Gateway)()
=======
	stopProjects := startProjectDispatch(ctx, opts, opts.Gateway.Backend.Projects)
	defer stopProjects()
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
	return serveRole(ctx, opts, netJoin(host, port), uds, "", "", handler)
}

func runMCP(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var configPath, automationPath string
	var stdio bool
	fs.StringVar(&configPath, "config", "", "")
	fs.StringVar(&automationPath, "automation-config", "", "")
	fs.BoolVar(&stdio, "stdio", false, "")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 || opts.Host == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if !stdio {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	cfg, err := LoadServerConfig(ctx, configPath)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if err := opts.Host.ConfigureLocal(cfg); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	_, closeRepo, err := wireLocalAutomation(ctx, opts, automationPath, cfg)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeRepo()
	stop := automationWorker(ctx, opts, opts.Gateway)
	defer stop()
	principal, ok := cfg.Principals[cfg.StdioPrincipal]
	if !ok {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	defer startWorkbenchWorker(ctx, opts.Gateway)()
	if err := mcpbridge.RunStdio(ctx, opts.Gateway, principal); err != nil && err != context.Canceled {
		return envelope.ExitCode(ports.ErrInternal)
	}
	return 0
}

func emit(opts Options, res envelope.Result) int {
	out := opts.Out
	if opts.MCPMode {
		out = opts.Err
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(res)
	if res.OK {
		return 0
	}
	if res.Error != nil {
		return envelope.ExitCode(res.Error.Code)
	}
	return envelope.ExitCode(ports.ErrInternal)
}

func printUsage(w io.Writer) {
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
	_, _ = fmt.Fprintln(w, "Usage: ato <run|list|status|task-surface|stop|resume|recover|inbox|answer|accept|resolve|input-add|input-list|receipts|receipt-ack|project|agent|system|serve|mcp|cluster|node|guest-test> [options]")
=======
	_, _ = fmt.Fprintln(w, "Usage: ato <run|list|status|stop|resume|recover|inbox|answer|accept|resolve|input-add|input-list|receipts|receipt-ack|project|agent|system|serve|mcp|cluster|node|automation|guest-test> [options]")
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
}
