// Package cli preserves the ATO v1 command tree and JSON stdout envelope.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

// Options configure CLI execution and long-running listeners.
type Options struct {
	Gateway *gateway.Gateway
	Host    *host.Services
	Out     io.Writer
	Err     io.Writer
	MCPMode bool
}

// RunReadOnly handles commands that can bypass writable host startup.
func RunReadOnly(ctx context.Context, opts Options, argv []string) (int, bool) {
	if len(argv) == 0 {
		return 0, false
	}
	if configArgs, selected := controllerArgs(argv); selected {
		opts = opts.withDefaults()
		opts.MCPMode = configArgs[0] == "mcp"
		return runCluster(ctx, opts, configArgs), true
	}
	if argv[0] == "cluster" && len(argv) > 1 && (argv[1] == "inbox" && controllerInboxFlag(argv[2:]) ||
		argv[1] == "status" && controllerWakeFlag(argv[2:])) {
		return runCluster(ctx, opts.withDefaults(), argv[1:]), true
	}
	switch argv[0] {
	case "run":
		return 0, runHelp(opts.withDefaults().Err, argv[1:])
	case "merge-preview":
		return runMergePreview(ctx, opts.withDefaults(), argv[1:]), true
	case "project":
		if len(argv) >= 4 && argv[1] == "call" && strings.ReplaceAll(argv[len(argv)-2], "-", "_") == string(catalog.IssueTaskRead) {
			return callWorkbench(ctx, opts.withDefaults(), argv[2:]), true
		}
		if len(argv) >= 3 && argv[1] == "evidence" {
			for i, arg := range argv[2:] {
				name, value, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
				if name != "section" {
					continue
				}
				if !inline && i+3 < len(argv) {
					value = argv[i+3]
				}
				if value == string(ports.EvidenceMergePreview) {
					return runTaskStyle(ctx, opts.withDefaults(), ports.OpEvidence, argv[2:]), true
				}
			}
		}
		return 0, false
	case "brief", "evidence":
		return runTaskRead(ctx, opts.withDefaults(), argv[0], argv[1:]), true
	case "status":
		if controllerWakeFlag(argv[1:]) {
			return runTaskCommand(ctx, opts.withDefaults(), argv), true
		}
		if statusDiagnosisFlag(argv[1:]) {
			return runStatusDiagnosis(ctx, opts.withDefaults(), argv[1:]), true
		}
		if isStatusSince(argv[1:]) {
			return runTaskRead(ctx, opts.withDefaults(), argv[0], argv[1:]), true
		}
		fallthrough
	case "list", "inbox":
		if argv[0] == "inbox" && controllerInboxFlag(argv[1:]) {
			return runTaskCommand(ctx, opts.withDefaults(), argv), true
		}
		// Explicit stdio principal selection still uses ConfigureLocal.
		if argv[0] != "inbox" && slices.ContainsFunc(argv[1:], func(arg string) bool {
			key, _, _ := strings.Cut(arg, "=")
			return key == "-config" || key == "--config"
		}) {
			return 0, false
		}
		if os.Getenv(sourcesEnv) == "" || host.LayoutFromEnv().Embedded() {
			return 0, false
		}
		return runTaskCommand(ctx, opts.withDefaults(), argv), true
	case "wait":
		if opts.Host == nil && host.LayoutFromEnv().Embedded() {
			return 0, false
		}
		return waitFlags(ctx, opts.withDefaults(), argv[1:]), true
	case "trace":
		if opts.Host == nil && host.LayoutFromEnv().Embedded() {
			return 0, false
		}
		return traceFlags(ctx, opts.withDefaults(), argv[1:]), true
	case "system":
		if len(argv) == 3 && argv[1] == "runtime-status" && argv[2] == "--issues" {
			report, err := host.LocalRuntimeIssues(ctx)
			return emitValue(opts.withDefaults(), report, err), true
		}
		if len(argv) > 1 && argv[1] == "notification-stats" {
			return runNotificationStats(ctx, opts.withDefaults(), argv[2:]), true
		}
		return 0, false
	case "decision-receipt", "receipts":
		if routedReceipt(argv[1:]) && !host.LayoutFromEnv().Embedded() {
			return runTaskCommand(ctx, opts.withDefaults(), argv), true
		}
		return 0, false
	default:
		return 0, false
	}
}

// A consumer key may itself be a valid qualified task reference.
func routedReceipt(args []string) bool {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		if _, err := sources.ParseRef(args[0]); err == nil {
			return true
		}
		args = args[1:]
	}
	for len(args) > 0 {
		key, value, assigned := strings.Cut(args[0], "=")
		args = args[1:]
		switch key {
		case "--source", "-source":
			return true
		case "--task-id", "-task-id", "--child-task-id", "-child-task-id":
			if !assigned && len(args) > 0 {
				value, args = args[0], args[1:]
			}
			if _, err := sources.ParseRef(value); err == nil {
				return true
			}
		case "--consumer", "-consumer":
			if !assigned && len(args) > 0 {
				args = args[1:]
			}
		}
	}
	return false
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
	if code, handled := RunReadOnly(ctx, opts, argv); handled {
		return code
	}
	if argv[0] == "goal" {
		return runTaskGoal(ctx, opts, argv[1:])
	}
	if slices.Contains(historyCommands, argv[0]) {
		return runTaskHistory(ctx, opts, argv[0], argv[1:])
	}
	switch argv[0] {
	case "--help", "-h", "help":
		printUsage(opts.Out)
		return 0
	case "repository":
		return runRepository(ctx, opts, argv[1:])
	case "web":
		return openWorkbench(ctx, opts, argv[1:])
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
	case "successor":
		return runSuccessor(ctx, opts, argv[1:])
	case "watch":
		return watch(ctx, opts, argv[1:])
	case "run":
		return localSpec(ctx, opts, argv[1:], true)
	case "nodes":
		return runNodes(ctx, opts, argv[1:])
	case "list", "status", "task-surface", "artifact", "artifact-read", "stop", "resume", "inbox", "answer", "accept", "decision-receipt", "resolve", "recover", "input-add", "input-list", "receipts", "receipt-ack":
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
	var selected, node string
	registry := os.Getenv(sourcesEnv)
	control := catalog.SourceControl(mapCommand(argv[0]))
	hasSources := registry != "" || opts.Gateway.Backend.ResolveTaskLink != nil || argv[0] == "inbox" && controllerInboxFlag(argv[1:])
	if control || argv[0] == "decision-receipt" || argv[0] == "receipts" || hasSources && (argv[0] == "list" || argv[0] == "status" || argv[0] == "inbox") {
		controlSelector(fs, "source", "configured task source ID", &selected)
	}
	if argv[0] == "list" || argv[0] == "inbox" {
		controlSelector(fs, "node", "filter controller tasks or action items by execution node", &node)
	}
	var repo, taskID, childID, requestID, questionID, answer, commit, product, inputDigest, run, recoverToken, recoverDigest, listCursor string
	var text, consumer, receipt, parentID, occurrence, evidence, artifactID string
	var followThrough string
	var offset int64
	var withdraws, supersedes string
	var materials []any
	var expectedBinding map[string]any
	var sourceRef map[string]any
	var timeout *int64
	var generation int64
	var foreground, checkHistory, details, overview, force bool
	var aggregate, controller bool
	var historyView ports.TaskHistoryView
	var statusConfig string
	args := map[string]any{}
	var cursor, limit int64
	controlSelector(fs, "repo", "", &repo)
	controlSelector(fs, "task-id", "", &taskID)
	controlSelector(fs, "child-task-id", "", &childID)
	if argv[0] == "artifact-read" {
		fs.StringVar(&artifactID, "artifact-id", "", "artifact ID from ato artifact")
		fs.Int64Var(&offset, "offset", 0, "byte offset")
	}
	fs.StringVar(&questionID, "question-id", "", "")
	if len(argv) > 1 && !strings.HasPrefix(argv[1], "-") && argv[0] != "list" {
		if argv[0] == "answer" && contract.ValidID(argv[1], "request") {
			questionID = argv[1]
		} else {
			taskID = argv[1]
		}
		argv = append([]string{argv[0]}, argv[2:]...)
	}
	controlSelector(fs, "request-id", "stable request key", &requestID)
	fs.StringVar(&answer, "answer", "", "")
	fs.StringVar(&occurrence, "occurrence-id", "", "")
	if argv[0] == "accept" {
		fs.StringVar(&evidence, "evidence", "", "read acceptance evidence from a regular file")
	}
	fs.StringVar(&text, "text", "", "")
	if argv[0] == "input-add" {
		fs.StringVar(&withdraws, "withdraw-input-id", "", "")
		fs.StringVar(&supersedes, "supersedes-input-id", "", "")
		fs.Func("materials", "", func(value string) error {
			var err error
			materials, err = parseMaterials(value)
			return err
		})
		fs.Func("source-ref", "JSON task input source reference", func(value string) error {
			var err error
			sourceRef, err = validate.StrictObject([]byte(value))
			return err
		})
	}
	fs.StringVar(&consumer, "consumer", "", "")
	fs.StringVar(&receipt, "receipt-id", "", "receipt ID for detail or acknowledgment")
	if argv[0] == "receipt-ack" {
		fs.StringVar(&followThrough, "follow-through", "", "record read, claim, or diagnose for the current notice occurrence")
	}
	controlSelector(fs, "parent-task-id", "", &parentID)
	if argv[0] == "resume" {
		fs.Func("expected-binding", "JSON run, generation and control epoch fence", func(value string) error {
			var err error
			expectedBinding, err = validate.StrictObject([]byte(value))
			return err
		})
		fs.BoolVar(&force, "force", false, "reopen the worker while a handoff awaits refreshed checks")
		fs.Func("timeout-seconds", "", func(value string) error {
			if timeout != nil || value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' }) {
				return fmt.Errorf("expected one nonnegative decimal timeout")
			}
			seconds, err := strconv.ParseInt(value, 10, 64)
			if err == nil {
				timeout = &seconds
			}
			return err
		})
	}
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
	var wakePreflight bool
	if argv[0] == "status" {
		fs.BoolVar(&wakePreflight, "controller-wake", false, "sample the original controller route on this host")
		for _, name := range []string{"command_cursor", "command_limit"} {
			fs.Func(strings.ReplaceAll(name, "_", "-"), "", func(value string) error {
				_, err := strconv.ParseInt(value, 10, 64)
				if err == nil {
					args[name] = json.Number(value)
				}
				return err
			})
		}
		fs.BoolVar(&overview, "overview", false, "Show a compact execution overview")
	}
	if argv[0] == "status" || argv[0] == "list" {
		fs.StringVar(&statusConfig, "config", "", "read as this local config's stdio principal")
	}
	if argv[0] == "list" {
		fs.StringVar(&listCursor, "cursor", "", "")
		for _, view := range []ports.TaskHistoryView{ports.HistoryOnly, ports.HistoryArchived, ports.HistoryAll, ports.HistoryPendingAcceptance} {
			fs.BoolFunc(string(view), "select the "+string(view)+" task view", func(value string) error {
				if value != "true" || historyView != ports.HistoryDefault {
					return fmt.Errorf("select a single task view")
				}
				historyView = view
				return nil
			})
		}
	} else if argv[0] == "inbox" {
		fs.BoolVar(&aggregate, "aggregate", false, "read authorized action items across tasks")
		controllerInboxFlagSet(fs, &controller)
		fs.StringVar(&listCursor, "cursor", "", "")
	} else {
		fs.Int64Var(&cursor, "cursor", 0, "")
	}
	fs.Int64Var(&limit, "limit", 0, "")
	if err := fs.Parse(argv[1:]); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	flags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { flags[f.Name] = true })
	op := mapCommand(argv[0])
	if aggregate {
		op = ports.OpActionItems
	} else if op == ports.OpInbox && flags["cursor"] {
		var err error
		cursor, err = strconv.ParseInt(listCursor, 0, 64)
		if err != nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
	}
	if flags["node"] {
		if op != ports.OpList && !aggregate {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		args["node"] = node
	}
	if historyView != ports.HistoryDefault {
		args["history_view"] = string(historyView)
	}
	if op == ports.OpArtifactRead {
		args["artifact_id"], args["offset"] = artifactID, offset
	}
	if repo != "" || flags["repo"] {
		if op == ports.OpActionItems {
			args["repo"] = strings.TrimPrefix(repo, "@")
		} else if op != ports.OpList {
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
	for name, value := range map[string]string{
		"task-id": taskID, "child-task-id": childID, "request-id": requestID,
		"question-id": questionID, "answer": answer, "commit": commit,
		"text": text, "consumer": consumer, "receipt-id": receipt, "parent-task-id": parentID,
		"product-id": product, "input-sha256": inputDigest, "run-id": run,
		"recovery-token": recoverToken, "evidence-sha256": recoverDigest, "occurrence-id": occurrence,
		"withdraw-input-id": withdraws, "supersedes-input-id": supersedes,
		"follow-through": followThrough,
	} {
		if value != "" || flags[name] {
			args[strings.ReplaceAll(name, "-", "_")] = value
		}
	}
	if flags["evidence"] {
		const maxEvidence = contract.MaxAcceptanceNoteBytes
		file, err := os.OpenFile(evidence, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		defer file.Close()
		note, err := platform.ReadRegular(file, maxEvidence)
		if err != nil || len(note) > maxEvidence {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		args["evidence"] = string(note)
	}
	if materials != nil {
		args["materials"] = materials
	}
	if sourceRef != nil {
		args["source_ref"] = sourceRef
	}
	if timeout != nil {
		args["timeout_seconds"] = *timeout
	}
	if expectedBinding != nil {
		args["expected_binding"] = expectedBinding
	}
	if force {
		args["force"] = true
	}
	if flags["generation"] {
		args["generation"] = generation
	}
	if flags["cursor"] {
		if op == ports.OpList || aggregate {
			args["cursor"] = listCursor
		} else {
			args["cursor"] = cursor
		}
	}
	if details {
		args["details"] = true
	}
	if checkHistory {
		args["check_history"] = true
	}
	if overview {
		args["overview"] = true
	}
	if flags["limit"] {
		args["limit"] = limit
	}
	if foreground {
		args["foreground"] = true
	}
	if !flags["request-id"] && catalog.RequiresRequestKey(op) {
		key, err := contract.NewID("request")
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		args["request_id"] = key
	}
	if flags["source"] && (selected == "" || flags["config"]) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Select a configured task source.", nil))
	}
	if controller && !aggregate {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Use inbox --aggregate --controller.", nil))
	}
	if controller {
		return localControllerInbox(ctx, opts, registry, selected, args)
	}
	explicitSource := flags["source"] || strings.Contains(taskID, ":") || strings.Contains(childID, ":") || strings.Contains(parentID, ":")
	if wakePreflight {
		if overview || flags["config"] || explicitSource || registry != "" && !host.LayoutFromEnv().Embedded() {
			return emit(opts, envelope.Fail(ports.ErrUsage, "Run the preflight on the owning controller with a native task ID.", nil))
		}
		return localControllerWake(ctx, opts, args)
	}
	if explicitSource && opts.Gateway.Backend.ResolveTaskLink != nil {
		if flags["source"] {
			args["source"] = selected
		}
		native, err := opts.Gateway.MigratedTaskLink(ctx, args)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if native != nil {
			if err := sources.CheckControlBinding(op, native); err != nil {
				return emit(opts, envelope.FromError(err))
			}
			args, explicitSource = native, false
		}
	}
	if catalog.SourceControl(op) && (explicitSource || registry != "" && opts.Gateway.Backend.OpenTasks == nil && catalog.SourceControlNeedsSelector(op)) {
		if flags["source"] {
			args["source"] = selected
		}
		return callSourceControl(ctx, opts, op, args)
	}
	if (op == ports.OpDecisionReceipt || op == ports.OpReceipts) && explicitSource {
		return querySources(ctx, opts, registry, selected, op, args, false)
	}
	if registry != "" && (opts.Gateway.Backend.OpenTasks == nil || explicitSource) && !flags["config"] && (op == ports.OpList || op == ports.OpStatus || op == ports.OpActionItems || op == ports.OpInbox) {
		return querySources(ctx, opts, registry, selected, op, args, overview)
	}
	caller := auth.LocalCaller()
	if flags["config"] {
		cfg, err := LoadServerConfig(ctx, statusConfig)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		p := cfg.Principals[cfg.StdioPrincipal]
		if opts.Host == nil || p.Name == "" || !p.HasScope(op) {
			return emit(opts, envelope.Fail(ports.ErrForbidden, "", nil))
		}
		if err := opts.Host.ConfigureLocal(cfg); err != nil {
			return emit(opts, envelope.FromError(err))
		}
		ctx = auth.WithPrincipal(auth.WithConfig(ctx, cfg), p)
		caller = auth.NetworkCaller(p, ports.OriginREST, ports.LocalAuthority)
	}
	res := opts.Gateway.Call(ctx, caller, op, args)
	return emitTaskStatus(opts, res, overview, opts.Gateway.Backend.OpenTasks != nil)
}

func mapCommand(name string) ports.Operation {
	return ports.Operation(strings.ReplaceAll(name, "-", "_"))
}

func parseMaterials(value string) ([]any, error) {
	var refs []any
	if err := json.Unmarshal([]byte(value), &refs); err != nil {
		return nil, err
	}
	if refs == nil {
		return nil, fmt.Errorf("expected a JSON array")
	}
	return refs, nil
}

func runProject(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	switch argv[0] {
	case "remote-delivery":
		return runRemoteDelivery(ctx, opts, argv[1:])
	case "retry-host-check":
		if len(argv) != 2 || opts.Host == nil || opts.Host.App == nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		receipt, err := opts.Host.App.RetryHostCheck(ctx, auth.LocalCaller(), ports.TaskTarget{TaskID: ports.TaskID(argv[1])})
		return emitValue(opts, receipt, err)
	case "migrate":
		return migrateWorkbench(ctx, opts, argv[1:])
	case "call":
		return callWorkbench(ctx, opts, argv[1:])
	case "resources":
		return runProjectResources(ctx, opts, argv[1:])
	case "collaborate":
		return runCollaboration(ctx, opts, auth.LocalCaller(), argv[1:])
	case "validate":
		return localSpec(ctx, opts, argv[1:], false)
	case "land", "recheck", "cleanup":
		return runProjectControl(ctx, opts, argv)
	case "resume-worktree":
		return runResumeWorktree(ctx, opts, argv[1:])
	case "archive":
		return runWorktreeArchive(ctx, opts, argv[1:])
	case "retire-worktrees":
		return runParentRetirement(ctx, opts, argv[1:])
	case "close-foreground":
		return runForegroundClose(ctx, opts, argv[1:])
	case "trace":
		if isFullTrace(argv[1:]) {
			return traceFlags(ctx, opts, argv[1:])
		}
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
	case "control-migration":
		return runControlMigration(ctx, opts, argv[1:])
	case "upgrade-preflight":
		return runUpgradePreflight(ctx, opts, argv[1:])
	case "worktree-storage":
		return runWorktreeStorage(ctx, opts, argv[1:])
	case "quota-grant", "quota-revoke":
		if len(argv) != 3 || opts.Host == nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		status, err := opts.Host.SetQuotaGrant(ctx, ports.TaskID(argv[1]), ports.RunID(argv[2]), argv[0] == "quota-grant")
		return emitValue(opts, status, err)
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
		if opts.Host == nil || opts.Host.Local == nil || len(argv) != 1 && argv[0] != "observer-serve" {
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
			return runBoardObserver(ctx, opts, argv[1:])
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
	if op == ports.OpTrace || op == ports.OpEvidence {
		fs.Int64("trace-version", 0, "")
		fs.Int64("event-id", 0, "")
		fs.String("run-id", "", "")
		fs.String("page-cursor", "", "")
		fs.String("source-instance", "", "")
	}
	if op == ports.OpReviews || op == ports.OpEvidence {
		fs.Int64("group-id", 0, "")
		fs.Int64("review-id", 0, "")
		fs.String("member-id", "", "")
		fs.String("section", "", "")
	}
	if op == ports.OpEvidence {
		for _, key := range []string{"preview-mode", "preview-cache", "left", "right", "base-oid"} {
			fs.String(key, "", "")
		}
		fs.Bool("check-history", false, "")
		fs.String("review-section", "", "")
		fs.String("check-id", "", "")
		fs.Int("wait-seconds", 0, "")
	}
	if op == ports.OpDiff || op == ports.OpEvidence {
		fs.Bool("stat", false, "")
		fs.Int64("attempt", 0, "")
	}
	if op == ports.OpDiff {
		fs.String("run-id", "", "")
	}
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	fs.Visit(func(f *flag.Flag) {
		args[strings.ReplaceAll(f.Name, "-", "_")] = f.Value.(flag.Getter).Get()
	})
	if op == ports.OpEvidence && args["section"] == string(ports.EvidenceMergePreview) {
		return readLocalEvidence(ctx, opts, "", args)
	}
	res := opts.Gateway.Call(ctx, auth.LocalCaller(), op, args)
	return emit(opts, res)
}

func httpBasePathFlag(fs *flag.FlagSet) *string {
	var basePath string
	fs.Func("base-path", "mount HTTP routes under a single path segment such as /cluster", func(value string) error {
		var err error
		basePath, err = http.NormalizeBasePath(value)
		return err
	})
	return &basePath
}

func bootstrapLocalService(ctx context.Context, opts *Options, cfg auth.Config) (func(), error) {
	closeHost := func() {}
	if opts.Host == nil {
		services, err := host.Bootstrap(ctx)
		if err != nil {
			return nil, err
		}
		closeHost = func() { _ = services.Close() }
		opts.Host, opts.Gateway = services, services.Gateway
	}
	if err := opts.Host.ConfigureLocal(cfg); err != nil {
		closeHost()
		return nil, err
	}
	if err := openProjectResourceListener(ctx, *opts); err != nil {
		closeHost()
		return nil, err
	}
	// Only the listener and its live reload publish scheduler authority.
	if err := opts.Host.PublishExecutionGrants(ctx, cfg); err != nil {
		closeHost()
		return nil, err
	}
	return closeHost, nil
}

func runServe(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var address, port, uds, cert, key, configPath string
	fs.StringVar(&address, "host", "127.0.0.1", "")
	fs.StringVar(&port, "port", "8787", "")
	fs.StringVar(&uds, "uds", "", "")
	fs.StringVar(&cert, "tls-cert", "", "")
	fs.StringVar(&key, "tls-key", "", "")
	fs.StringVar(&configPath, "config", "", "")
	basePath := httpBasePathFlag(fs)
	dist := fs.String("execution-board-dist", "", "override the bundled execution board with a Vite release directory")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if err := validateServeUnixFlags(fs); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	cfg, err := LoadServerConfig(ctx, configPath)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	assets, closeAssets, err := loadExecutionBoardRelease(*dist)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeAssets()
	closeHost, err := bootstrapLocalService(ctx, &opts, cfg)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeHost()
	store := auth.NewConfigStore(cfg)
	wireLocalCredentialReload(opts.Host, store)
	var localProjects *application.Projects
	if opts.Host != nil {
		localProjects = opts.Host.Projects
	}
	wireProjectConfigReload(localProjects, store)
	var browserRevocationPath string
	if opts.Host != nil && opts.Host.Layout.StateRoot != "" {
		browserRevocationPath = filepath.Join(opts.Host.Layout.StateRoot, "browser-revocations.json")
	}
	svc := &http.Service{
		ConfigSource:          store.Current,
		Gateway:               opts.Gateway,
		Ops:                   catalog.ServerOperations(ports.LocalAuthority, false),
		MCPPath:               "/mcp",
		BasePath:              *basePath,
		Role:                  "standalone",
		ExecutionBoardAssets:  assets,
		TrustUnixSocketProxy:  uds != "",
		BrowserRevocationPath: browserRevocationPath,
	}
	handler := svc.NewHandler()
	if db := opts.Host.Controller; db != nil && len(db.EmbeddedPeers()) > 0 {
		bound, release, err := desktopNodeHandler(ctx, opts.Host, store, handler, *basePath)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer release()
		handler = bound
	}
	defer startBoardNotificationOutbox(ctx, opts, opts.Gateway, store)()
	launcherEnv := opts.Host.LauncherEnvironment()
	defer watchConfigReload(ctx, opts.Err, store, func(ctx context.Context) (auth.Config, error) {
		next, err := reloadStandalone(ctx, configPath, cfg, launcherEnv)
		if err == nil {
			err = opts.Host.PublishExecutionGrants(ctx, next)
		}
		return next, err
	})()
	stopProjects := startProjectDispatch(ctx, opts, opts.Gateway.Backend.Dispatch)
	defer stopProjects()
	return serveRole(ctx, opts, netJoin(address, port), uds, cert, key, handler)
}

func runMCP(ctx context.Context, opts Options, argv []string) int {
	opts.MCPMode = true
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var configPath string
	var stdio bool
	fs.StringVar(&configPath, "config", "", "")
	fs.BoolVar(&stdio, "stdio", false, "")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 || !stdio || configPath == "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	cfg, err := LoadStdioServerConfig(ctx, configPath)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	principal, ok := cfg.Principals[cfg.StdioPrincipal]
	if !ok {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "", nil))
	}
	closeHost, err := bootstrapLocalService(ctx, &opts, cfg)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer closeHost()
	defer startProjectDispatch(ctx, opts, opts.Gateway.Backend.Dispatch)()
	if err := mcpbridge.RunStdio(auth.WithConfig(ctx, cfg), opts.Gateway, principal, false); err != nil && err != context.Canceled {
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
	_, _ = fmt.Fprintln(w, "Usage: ato <web|repository|run|nodes|list|brief|merge-preview|successor|trace|evidence|watch|status|wait|withdraw|supersede|archive|restore|history|goal|retire|prune|task-surface|artifact|artifact-read|stop|resume|recover|inbox|answer|accept|decision-receipt|resolve|input-add|input-list|receipts|receipt-ack|project|agent|system|serve|mcp|cluster|node|automation|guest-test> [options]")
	_, _ = fmt.Fprintln(w, successorUsage)
	_, _ = fmt.Fprintln(w, "Replace desktop execution node enrollment with ato nodes configure --file FILE. Restart ato serve after membership changes.")
	_, _ = fmt.Fprintln(w, "Watch a task with ato watch TASK_ID [--json] [--interval 1s].\nOpen the execution workbench with ato web [--task-id ID [--child-task-id ID] [--run-id ID]] [--print-url].")
	_, _ = fmt.Fprintln(w, "List archived tasks with ato list --archived or read receipts with ato history TASK_ID.")
	_, _ = fmt.Fprintln(w, "Read cross-task action items with ato inbox --aggregate or ato cluster inbox --aggregate --config FILE.")
	_, _ = fmt.Fprintln(w, "Catch up read-only with ato inbox --aggregate --controller [--parent-task-id P --consumer KEY].")
	_, _ = fmt.Fprintln(w, "Archive a terminal local worktree with ato project archive --help.\nConfigure local placement with ato system worktree-storage get, set ABSOLUTE_PATH, or reset.")
	_, _ = fmt.Fprintln(w, "Inspect local checkout discrepancies, active alerts and historical incidents with ato system runtime-status --issues.")
	_, _ = fmt.Fprintln(w, "Check the candidate against local state with ato system upgrade-preflight [--closeout FILE --sha256 DIGEST].")
	_, _ = fmt.Fprintln(w, "Review completed parent worktrees with ato project retire-worktrees --help.")
	_, _ = fmt.Fprintln(w, "Record a local operator's foreground delivery with ato project close-foreground TASK_ID --help.")
}
