// Command ato is the Go transport entrypoint with local composition wiring.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	services, err := host.Bootstrap(ctx)
	if err != nil {
		os.Exit(1)
	}
	if handled, err := host.ServeInternalExecutor(ctx, os.Args[1:], services); handled {
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	opts := cli.Options{
		Gateway: services.Gateway,
		Host:    services,
		MCPMode: isMCP(os.Args[1:]),
	}
	os.Exit(cli.Run(ctx, opts, os.Args[1:]))
}

func isMCP(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	if argv[0] == "mcp" {
		return true
	}
	return len(argv) >= 2 && argv[0] == "cluster" && argv[1] == "mcp"
}
