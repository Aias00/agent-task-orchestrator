package cli

import (
	"context"
	"flag"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func workerVersionFlags(fs *flag.FlagSet, op ports.Operation, args map[string]any, cluster bool) {
	switch op {
	case ports.OpWorkerVersions:
		if cluster {
			fs.BoolFunc("refresh", "probe the selected node now", func(v string) error { args["refresh"] = v == "true"; return nil })
		}
	case ports.OpWorkerVersionPreview, ports.OpWorkerVersionUpgrade:
		fs.Func("provider", "codex, claude, cursor or pi", func(v string) error { args["provider"] = v; return nil })
		fs.Func("version", "exact release version", func(v string) error { args["version"] = v; return nil })
	}
}

func runLocalWorkerVersion(ctx context.Context, opts Options, op ports.Operation, argv []string) int {
	fs := flag.NewFlagSet("agent "+string(op), flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	args := map[string]any{}
	workerVersionFlags(fs, op, args, false)
	var q ports.WorkerVersionRequest
	if op == ports.OpWorkerVersionUpgrade || op == ports.OpWorkerVersionStatus {
		fs.Func("request-id", "stable operation key", func(v string) error { q.Key = ports.RequestKey(v); return nil })
	}
	if op == ports.OpWorkerVersionUpgrade {
		fs.BoolVar(&q.Confirm, "confirm", false, "install this exact release")
	}
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		if err == flag.ErrHelp {
			return 0
		}
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	kind, _ := args["provider"].(string)
	q.Provider = ports.ProviderKind(kind)
	q.Version, _ = args["version"].(string)
	result, err := host.LocalWorkerVersions(ctx, host.LayoutFromEnv(), op, q)
	return emitValue(opts, result, err)
}

func workerVersionOperation(name string) (ports.Operation, bool) {
	op := ports.Operation(strings.ReplaceAll(name, "-", "_"))
	_, ok := catalog.WorkerVersionOperations[op]
	return op, ok
}
