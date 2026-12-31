package cli

import (
	"context"
	"flag"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func statusDiagnosisFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		name, _, _ := strings.Cut(a, "=")
		if name == "-diagnosis" || name == "--diagnosis" {
			return a != "--diagnosis=false" && a != "-diagnosis=false"
		}
	}
	return false
}

func runStatusDiagnosis(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("status --diagnosis", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	id := ""
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		id, argv = argv[0], argv[1:]
	}
	fs.StringVar(&id, "task-id", id, "Task or parent ID")
	child := fs.String("child-task-id", "", "Select a workflow member")
	run := fs.String("run-id", "", "Select an exact run")
	config := fs.String("config", "", "Read as the local config's stdio principal")
	diagnosis := fs.Bool("diagnosis", true, "Read stall diagnosis and takeover brief")
	if err := fs.Parse(argv); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 || !*diagnosis {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	args := map[string]any{"task_id": id, "section": string(ports.EvidenceStallDiagnosis)}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "run-id":
			args["run_id"] = *run
		case "child-task-id":
			args["child_task_id"] = *child
		}
	})
	if _, err := validate.LocalCLIArguments(ports.OpEvidence, args); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	return readLocalEvidence(ctx, opts, *config, args)
}

func runMergePreview(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("merge-preview", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	id := ""
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		id, argv = argv[0], argv[1:]
	}
	fs.StringVar(&id, "task-id", id, "Authorized task or parent")
	config := fs.String("config", "", "Use the configured evidence principal")
	fs.String("child-task-id", "", "Workflow integration target")
	fs.String("mode", "ordered_dependencies", "pair, ordered_dependencies or scope")
	fs.String("left", "", "First member ID or full commit OID")
	fs.String("right", "", "Second member ID or full commit OID")
	fs.String("base-oid", "", "Explicit common ancestor for pair")
	cached := fs.Bool("cached", false, "Revalidate the last report without recomputing")
	if err := fs.Parse(argv); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	args := map[string]any{"task_id": id, "section": string(ports.EvidenceMergePreview)}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config", "cached", "task-id":
		case "mode":
			args["preview_mode"] = f.Value.String()
		default:
			args[strings.ReplaceAll(f.Name, "-", "_")] = f.Value.String()
		}
	})
	if *cached {
		args["preview_cache"] = "only"
	}
	if _, err := validate.LocalCLIArguments(ports.OpEvidence, args); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	return readLocalEvidence(ctx, opts, *config, args)
}

func readLocalEvidence(ctx context.Context, opts Options, configPath string, args map[string]any) int {
	caller := auth.LocalCaller()
	var cfg auth.Config
	if configPath != "" {
		var err error
		cfg, err = LoadServerConfig(ctx, configPath)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		principal := cfg.Principals[cfg.StdioPrincipal]
		if principal.Name == "" || principal.Authority != ports.LocalAuthority || !principal.HasScope(ports.OpEvidence) {
			return emit(opts, envelope.FromError(contract.Error(ports.ErrForbidden, nil)))
		}
		ctx = auth.WithPrincipal(auth.WithConfig(ctx, cfg), principal)
		caller = auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority)
	}
	g := opts.Gateway
	if configPath != "" || g.Backend.Queries == nil {
		services, err := host.BootstrapReadOnly(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer services.Close()
		if configPath != "" {
			services.ConfigureTaskReads(cfg)
			services.Gateway.Backend.Authorizer = services.Queries.Auth
		}
		g = services.Gateway
	}
	return emit(opts, g.Call(ctx, caller, ports.OpEvidence, args))
}
