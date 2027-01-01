package cli

import (
	"context"
	"flag"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func RunStandalone(ctx context.Context, opts Options, argv []string) (int, bool) {
	opts = opts.withDefaults()
	if len(argv) > 0 {
		if actionArgs, ok := controllerArgs(argv); ok {
			opts.MCPMode = actionArgs[0] == "mcp"
			return runCluster(ctx, opts, actionArgs), true
		}
		switch argv[0] {
		case "nodes":
			if host.LayoutFromEnv().Embedded() && (len(argv) == 1 || argv[1] == "configure") {
				return 0, false
			}
			return runNodes(ctx, opts, argv[1:]), true
		case "run":
			if selectsRemoteSpec(argv[1:], true) {
				return localSpec(ctx, opts, argv[1:], true), true
			}
			layout := host.LayoutFromEnv()
			if _, err := os.Lstat(layout.TasksDB); (os.IsNotExist(err) || layout.Initializing()) && !runHelp(io.Discard, argv[1:]) {
				if _, err = host.InitializeDesktop(ctx, layout); err != nil {
					return emitValue(opts, nil, err), true
				}
			}
		case "project":
			if len(argv) > 1 && argv[1] == "validate" && selectsRemoteSpec(argv[2:], false) {
				return localSpec(ctx, opts, argv[2:], false), true
			}
		default:
			op := mapCommand(argv[0])
			if os.Getenv(sourcesEnv) != "" && !host.LayoutFromEnv().Embedded() && (catalog.SourceControlNeedsSelector(op) ||
				(op == ports.OpInputAdd || op == ports.OpReceiptAck) && selectsRemoteControl(argv[1:])) {
				return runTaskCommand(ctx, opts, argv), true
			}
		}
	}
	if len(argv) > 0 && slices.Contains(historyCommands, argv[0]) {
		return runTaskHistory(ctx, opts, argv[0], argv[1:]), true
	}
	if len(argv) > 0 && argv[0] == "repository" {
		return runRepository(ctx, opts, argv[1:]), true
	}
	if len(argv) > 0 && argv[0] == "web" {
		return openWorkbench(ctx, opts, argv[1:]), true
	}
	if len(argv) > 0 && argv[0] == "serve" {
		return runServe(ctx, opts, argv[1:]), true
	}
	if len(argv) > 0 && argv[0] == "mcp" {
		return runMCP(ctx, opts, argv[1:]), true
	}
	if len(argv) > 0 && argv[0] == "guest-test" {
		return runGuestTest(ctx, opts, argv[1:]), true
	}
	if len(argv) == 1 && (argv[0] == "version" || argv[0] == "--version" || argv[0] == "--help" || argv[0] == "-h" || argv[0] == "help") {
		return Run(ctx, opts, argv), true
	}
	if len(argv) < 2 {
		return 0, false
	}
	group, action := argv[0], argv[1]
	if group == "system" && action == "control-migration" {
		return runControlMigration(ctx, opts, argv[2:]), true
	}
	if op, ok := workerVersionOperation(action); group == "agent" && ok {
		return runLocalWorkerVersion(ctx, opts, op, argv[2:]), true
	}
	if group == "system" && action == "upgrade-permissions" {
		if len(argv) != 3 || argv[2] != "--confirm" {
			return emit(opts, envelope.Fail(ports.ErrUsage, "Expected --confirm to repair private database permissions.", nil)), true
		}
		n, err := sqlite.TightenLedgerModes(host.LayoutFromEnv().TasksDB)
		return emitValue(opts, map[string]int{"repaired_files": n}, err), true
	}
	if group == "system" && action == "upgrade-snapshot" {
		if len(argv) != 3 {
			return emit(opts, envelope.Fail(ports.ErrUsage, "Expected a new absolute snapshot directory.", nil)), true
		}
		layout := host.LayoutFromEnv()
		if argv[2] == "--source-status" {
			schema, draining, err := sqlite.UpgradeSourceSchema(ctx, layout.TasksDB)
			return emitValue(opts, map[string]any{"schema": schema, "draining": draining}, err), true
		}
		result, err := host.SnapshotUpgradeSource(ctx, layout, argv[2])
		return emitValue(opts, result, err), true
	}
	if group == "system" && action == "upgrade-preflight" {
		return runUpgradePreflight(ctx, opts, argv[2:]), true
	}
	if group == "system" && action == "worktree-storage" {
		return runWorktreeStorage(ctx, opts, argv[2:]), true
	}
	if group == "system" && action == "check-worker-test-env" {
		return runWorkerProbe(ctx, opts, argv[2:]), true
	}
	if group == "project" && action == "remote-delivery" && len(argv) == 3 && (argv[2] == "--help" || argv[2] == "-h") {
		return runRemoteDelivery(ctx, opts, argv[2:]), true
	}
	if group == "project" && action == "archive" {
		return runWorktreeArchive(ctx, opts, argv[2:]), true
	}
	if group == "project" && action == "retire-worktrees" {
		return runParentRetirement(ctx, opts, argv[2:]), true
	}
	if group == "system" && action == "collaboration-schema" {
		return migrateLocalCollaboration(ctx, opts, argv[2:]), true
	}
	if group == "cluster" || group == "node" {
		opts.MCPMode = action == "mcp"
		return Run(ctx, opts, argv), true
	}
	if !(group == "agent" && action == "doctor") &&
		!(group == "system" && (action == "initialize" || action == "migrate" || action == "rollback" || action == "drain-legacy" || action == "reopen-node")) {
		return 0, false
	}
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var versions, confirm bool
	var target string
	if action == "doctor" {
		fs.BoolVar(&versions, "probe-versions", false, "")
	} else {
		fs.StringVar(&target, "target", "local", "")
		fs.BoolVar(&confirm, "confirm", false, "")
	}
	if err := fs.Parse(argv[2:]); err != nil || fs.NArg() != 0 || action != "doctor" && !confirm {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil)), true
	}
	layout := host.LayoutFromEnv()
	if action == "doctor" {
		report, err := host.WorkerDoctor(ctx, layout, versions)
		return emitValue(opts, report, err), true
	}
	if action == "initialize" && target == "local" {
		report, err := host.InitializeDesktop(ctx, layout)
		return emitValue(opts, report, err), true
	}
	report, err := host.Maintenance(ctx, layout, action, target)
	return emitValue(opts, report, err), true
}

func emitValue(opts Options, value any, err error) int {
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	return emit(opts, envelope.OK(value))
}

func runGuestTest(ctx context.Context, opts Options, argv []string) int {
	if len(argv) < 2 || argv[0] != "--" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	result, err := host.GuestTest(ctx, host.LayoutFromEnv(), argv[1:])
	_, _ = opts.Out.Write(result.Stdout)
	_, _ = opts.Err.Write(result.Stderr)
	if err != nil {
		opts.MCPMode = true
		return emit(opts, envelope.FromError(err))
	}
	if result.ExitCode != nil {
		return *result.ExitCode
	}
	opts.MCPMode = true
	return emit(opts, envelope.Fail(result.Code, "", nil))
}

func runWorktreeStorage(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Use ato system worktree-storage get, set ABSOLUTE_PATH, or reset.", nil))
	}
	var path string
	switch {
	case len(argv) == 1 && (argv[0] == "get" || argv[0] == "reset"):
	case len(argv) == 2 && argv[0] == "set":
		path = argv[1]
	default:
		return emit(opts, envelope.Fail(ports.ErrUsage, "Use ato system worktree-storage get, set ABSOLUTE_PATH, or reset.", nil))
	}
	result, err := host.ConfigureWorktreeStorage(ctx, host.LayoutFromEnv(), argv[0], path)
	return emitValue(opts, result, err)
}

func selectsRemoteControl(argv []string) bool {
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			break
		}
		if arg == "-source" || arg == "--source" || strings.HasPrefix(arg, "-source=") || strings.HasPrefix(arg, "--source=") {
			return true
		}
		if i == 0 && !strings.HasPrefix(arg, "-") && strings.Contains(arg, ":") {
			return true
		}
		for _, flagName := range []string{"-task-id", "--task-id", "-child-task-id", "--child-task-id", "-parent-task-id", "--parent-task-id"} {
			if arg == flagName && i+1 < len(argv) {
				if strings.Contains(argv[i+1], ":") {
					return true
				}
				i++
				break
			}
			if val, ok := strings.CutPrefix(arg, flagName+"="); ok && strings.Contains(val, ":") {
				return true
			}
		}
	}
	return false
}
