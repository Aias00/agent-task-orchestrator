// Command ato is the Go transport entrypoint. Application backends are injected at integration time.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	opts := cli.Options{
		Gateway: &gateway.Gateway{
			Backend: gateway.Backend{
				// Projector is injected at integration; nil keeps raw ports DTOs.
			},
		},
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
