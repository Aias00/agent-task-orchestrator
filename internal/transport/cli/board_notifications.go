package cli

import (
	"context"
	"flag"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func runBoardObserver(ctx context.Context, opts Options, args []string) int {
	if len(args) == 0 {
		return emitValue(opts, nil, opts.Host.ServeObserver(ctx))
	}
	flags := flag.NewFlagSet("observer-serve", flag.ContinueOnError)
	flags.SetOutput(opts.Err)
	path := flags.String("config", "", "local authorization configuration for Codex notification routes")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *path == "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	cfg, err := LoadServerConfig(ctx, *path)
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	if err := opts.Host.ConfigureLocal(cfg); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	store := auth.NewConfigStore(cfg)
	defer watchConfigReload(ctx, opts.Err, store, func(ctx context.Context) (auth.Config, error) {
		return reloadStandalone(ctx, *path, cfg, nil)
	})()
	poll := opts.Host.Layout.BoardCodexPoll(opts.Host.Gateway, store.Current,
		func(code ports.ErrorCode) { _, _ = fmt.Fprintln(opts.Err, code) })
	return emitValue(opts, nil, opts.Host.ServeObserverWithNotifications(ctx, poll))
}

func startBoardNotificationOutbox(ctx context.Context, opts Options, gw *gateway.Gateway, cfg *auth.ConfigStore) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		host.RunBoardNotificationOutbox(ctx, gw, cfg.Current, func(code ports.ErrorCode) { _, _ = fmt.Fprintln(opts.Err, code) })
	}()
	return func() {
		cancel()
		<-done
	}
}
