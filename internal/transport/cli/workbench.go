package cli

import (
	"context"
	"flag"
	"os"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func migrateWorkbench(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("project migrate", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	config := fs.String("config", "", "enroll configured principals and repository aliases")
	confirm := fs.Bool("confirm", false, "apply collaboration schema migration")
	if fs.Parse(argv) != nil || !*confirm || fs.NArg() != 0 || opts.Host == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	var cfg auth.Config
	if *config != "" {
		var err error
		cfg, err = LoadServerConfig(ctx, *config)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	p, err := opts.Host.MigrateProjects(ctx, cfg)
	return emitValue(opts, p, err)
}

func workbenchJSON(value string) (map[string]any, error) {
	if path, ok := strings.CutPrefix(value, "@"); ok {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 2<<20 {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, &ports.APIError{Code: ports.ErrUsage}
		}
		value = string(body)
	}
	if len(value) > 2<<20 {
		return nil, &ports.APIError{Code: ports.ErrUsage}
	}
	return validate.StrictObject([]byte(value))
}

func callWorkbench(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("project call", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	config := fs.String("config", "", "optional local service configuration")
	if fs.Parse(argv) != nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	argv = fs.Args()
	if len(argv) != 2 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "Usage: ato project call OPERATION JSON_OR_@FILE", nil))
	}
	op := ports.Operation(strings.ReplaceAll(argv[0], "-", "_"))
	if !catalog.WorkbenchOperation(op) {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	args, err := workbenchJSON(argv[1])
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	preview := op == catalog.IssueTaskRead && args["section"] == string(ports.EvidenceMergePreview)
	if op == catalog.IssueTaskRead && opts.Host == nil && opts.Gateway.Backend.Workbench == nil {
		// The @file has already been parsed. Use precisely this document for
		// startup selection and for the operation, including the Issue proxy.
		open := host.Bootstrap
		if preview {
			open = host.BootstrapReadOnly
		}
		services, err := open(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer services.Close()
		opts.Host, opts.Gateway = services, services.Gateway
	}
	var cfg auth.Config
	if *config != "" {
		if opts.Host == nil {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		cfg, err = LoadServerConfig(ctx, *config)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if !preview {
			err = opts.Host.ConfigureLocal(cfg)
		}
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	if preview && opts.Host != nil && opts.Host.ProjectStore == nil {
		if err := opts.Host.OpenProjectReads(ctx, cfg); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	if catalog.IsResourceOperation(op) {
		if opts.Host == nil {
			return emit(opts, envelope.Fail(ports.ErrUnsupportedCapability, "", nil))
		}
		if err := opts.Host.OpenProjectResources(ctx); err != nil {
			return emit(opts, envelope.FromError(err))
		}
	}
	return emit(opts, opts.Gateway.Call(ctx, auth.LocalCaller(), op, args))
}
