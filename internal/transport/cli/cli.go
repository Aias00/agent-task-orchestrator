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

var version = host.Version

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
		_, _ = fmt.Fprintf(opts.Out, "ato %s\n", version)
		return 0
	}
	switch argv[0] {
	case "serve":
		return runServe(ctx, opts, argv[1:])
	case "mcp":
		return runMCP(ctx, opts, argv[1:])
	case "cluster":
		return runCluster(ctx, opts, argv[1:])
	case "node":
		return runNode(ctx, opts, argv[1:])
	case "run":
		return localSpec(ctx, opts, argv[1:], true)
	case "list", "status", "stop", "resume", "inbox", "answer", "accept", "resolve", "recover":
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
	var generation int64
	var foreground, checkHistory bool
	var cursor, limit int64
	fs.StringVar(&repo, "repo", "", "")
	fs.StringVar(&taskID, "task-id", "", "")
	if len(argv) > 1 && !strings.HasPrefix(argv[1], "-") && argv[0] != "run" && argv[0] != "list" {
		taskID = argv[1]
		argv = append([]string{argv[0]}, argv[2:]...)
	}
	fs.StringVar(&childID, "child-task-id", "", "")
	fs.StringVar(&requestID, "request-id", "", "")
	fs.StringVar(&questionID, "question-id", "", "")
	fs.StringVar(&answer, "answer", "", "")
	fs.StringVar(&commit, "commit", "", "")
	fs.StringVar(&product, "product-id", "", "")
	fs.StringVar(&inputDigest, "input-sha256", "", "")
	fs.StringVar(&run, "run-id", "", "")
	fs.StringVar(&recoverToken, "recovery-token", "", "")
	fs.StringVar(&recoverDigest, "evidence-sha256", "", "")
	fs.Int64Var(&generation, "generation", -1, "")
	fs.BoolVar(&foreground, "foreground", false, "")
	fs.BoolVar(&checkHistory, "check-history", false, "")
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
		args["repo"] = repo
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
	for key, value := range map[string]string{"product_id": product, "input_sha256": inputDigest, "run_id": run, "recovery_token": recoverToken, "evidence_sha256": recoverDigest} {
		if value != "" {
			args[key] = value
		}
	}
	if generation >= 0 {
		args["generation"] = generation
	}
	if listCursor != "" {
		args["cursor"] = listCursor
	}
	if checkHistory {
		args["check_history"] = true
	}
	if cursor != 0 {
		args["cursor"] = cursor
	}
	if limit != 0 {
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
	case "validate":
		return localSpec(ctx, opts, argv[1:], false)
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
	case "status", "runtime-status":
		res := opts.Gateway.Call(ctx, auth.LocalCaller(), ports.OpRuntimeStatus, nil)
		return emit(opts, res)
	case "drain":
		fs := flag.NewFlagSet("drain", flag.ContinueOnError)
		fs.SetOutput(opts.Err)
		var mode, requestID string
		fs.StringVar(&mode, "mode", "", "")
		fs.StringVar(&requestID, "request-id", "", "")
		_ = fs.Parse(argv[1:])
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
	var repo, spec, taskID string
	var cursor, limit int64
	fs.StringVar(&repo, "repo", "", "")
	fs.StringVar(&spec, "spec", "", "")
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		taskID = argv[0]
		argv = argv[1:]
	}
	fs.StringVar(&taskID, "task-id", taskID, "")
	fs.Int64Var(&cursor, "cursor", 0, "")
	fs.Int64Var(&limit, "limit", 0, "")
	_ = fs.Parse(argv)
	args := map[string]any{}
	if repo != "" {
		args["repo"] = repo
	}
	if spec != "" {
		args["spec"] = spec
	}
	if taskID != "" {
		args["task_id"] = taskID
	}
	if cursor != 0 {
		args["cursor"] = cursor
	}
	if limit != 0 {
		args["limit"] = limit
	}
	res := opts.Gateway.Call(ctx, auth.LocalCaller(), op, args)
	return emit(opts, res)
}

func runServe(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var host, port, uds, configPath string
	fs.StringVar(&host, "host", "127.0.0.1", "")
	fs.StringVar(&port, "port", "8787", "")
	fs.StringVar(&uds, "uds", "", "")
	fs.StringVar(&configPath, "config", "", "")
	_ = fs.Parse(argv)
	cfg, err := LoadServerConfig(ctx, configPath)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if err := opts.Host.ConfigureLocal(cfg); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	svc := &http.Service{
		Config:  cfg,
		Gateway: opts.Gateway,
		Ops:     catalog.LocalOperations,
		MCPPath: "/mcp",
	}
	handler := svc.NewHandler()
	return serveRole(ctx, opts, netJoin(host, port), uds, "", "", handler)
}

func runMCP(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var configPath string
	var stdio bool
	fs.StringVar(&configPath, "config", "", "")
	fs.BoolVar(&stdio, "stdio", false, "")
	_ = fs.Parse(argv)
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
	principal, ok := cfg.Principals[cfg.StdioPrincipal]
	if !ok {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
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
	_, _ = fmt.Fprintln(w, "ato: submit and manage durable agent tasks (transport build)")
}
