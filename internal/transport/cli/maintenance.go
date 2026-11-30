package cli

import (
	"context"
	"flag"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func RunStandalone(ctx context.Context, opts Options, argv []string) (int, bool) {
	opts = opts.withDefaults()
	if len(argv) == 1 && (argv[0] == "version" || argv[0] == "--version") {
		return Run(ctx, opts, argv), true
	}
	if len(argv) < 2 {
		return 0, false
	}
	group, action := argv[0], argv[1]
	if group == "cluster" || group == "node" {
		opts.MCPMode = action == "mcp"
		return Run(ctx, opts, argv), true
	}
	if !(group == "agent" && action == "doctor") &&
		!(group == "system" && (action == "initialize" || action == "migrate" || action == "rollback")) {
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
		report, err := host.Doctor(ctx, layout, versions)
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
