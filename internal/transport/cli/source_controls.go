package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

func loadControlSources() (*auth.TaskSources, func(), error) {
	path := os.Getenv(sourcesEnv)
	if path == "" {
		return nil, func() {}, contract.ErrorDetail(ports.ErrUsage, nil, "Configure ATO_SOURCES_FILE to select a task authority.")
	}
	cfg, err := loadSources(path)
	if err != nil {
		return nil, func() {}, err
	}
	registry := &auth.TaskSources{Local: cfg.Local}
	for _, c := range cfg.Clusters {
		client, _ := clusterClient(c)
		registry.Clusters = append(registry.Clusters, auth.TaskCluster{ID: c.ID, Origin: c.Origin,
			Token: configuredPrincipalSecret(c.TokenEnv, c.TokenFile), Client: client})
	}
	return registry, func() {
		for _, peer := range registry.Clusters {
			if peer.Client != nil {
				peer.Client.CloseIdleConnections()
			}
		}
	}, nil
}

func callSourceControl(ctx context.Context, opts Options, op ports.Operation, args map[string]any) int {
	registry, closeIdle, err := loadControlSources()
	defer closeIdle()
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if op != ports.OpNodes {
		selection, err := sources.SelectControl(registry, op, args)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		if selection.Cluster == nil && opts.Gateway.Backend.Commands == nil && opts.Host == nil {
			local, err := host.Bootstrap(ctx)
			if err != nil {
				return emit(opts, envelope.FromError(err))
			}
			defer local.Close()
			opts.Gateway = local.Gateway
		}
	}
	var guard func([]byte) bool
	if op == ports.OpInputAdd {
		tokens := make([]string, 0, len(registry.Clusters))
		for _, peer := range registry.Clusters {
			tokens = append(tokens, peer.Token)
		}
		guard = host.CLIMaterialGuard(tokens)
	}
	ctx = gateway.WithCLISources(ctx, registry, guard)
	return emit(opts, opts.Gateway.Call(ctx, auth.LocalCaller(), op, args))
}

func runNodes(ctx context.Context, opts Options, argv []string) int {
	if len(argv) > 0 && argv[0] == "configure" {
		return configureNodes(ctx, opts, argv[1:])
	}
	fs := flag.NewFlagSet("nodes", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	selected := fs.String("source", "all", "configured controller ID or all")
	if err := fs.Parse(argv); err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if !visitedFlag(fs, "source") && opts.Gateway.Backend.OpenTasks != nil {
		return emit(opts, opts.Gateway.Call(ctx, auth.LocalCaller(), ports.OpNodes, nil))
	}
	return callSourceControl(ctx, opts, ports.OpNodes, map[string]any{"source": *selected})
}

func selectsRemoteSpec(argv []string, submit bool) bool {
	var flags localSpecFlags
	fs := flags.flagSet(io.Discard, submit)
	_ = fs.Parse(argv)
	return visitedFlag(fs, "source") || visitedFlag(fs, "node") &&
		(strings.Contains(flags.node, ":") || os.Getenv(sourcesEnv) != "" && !host.LayoutFromEnv().Embedded())
}

func visitedFlag(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) { found = found || f.Name == name })
	return found
}

func controlSelector(fs *flag.FlagSet, name, help string, target *string) {
	var seen bool
	fs.Func(name, help, func(value string) error {
		if (seen || *target != "") && *target != value {
			return fmt.Errorf("conflicting --%s selectors", name)
		}
		seen = true
		*target = value
		return nil
	})
}
