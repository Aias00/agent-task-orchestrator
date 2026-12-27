// Command ato is the Go transport entrypoint with local composition wiring.
package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func main() { os.Exit(run(context.Background())) }

func run(ctx context.Context) int {
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if code, handled := cli.RunReadOnly(ctx, cli.Options{}, os.Args[1:]); handled {
		return code
	}
	if code, handled := cli.RunStandalone(ctx, cli.Options{}, os.Args[1:]); handled {
		return code
	}
	services, err := host.Bootstrap(ctx)
	if err != nil {
		if code, handled := cli.RunWithIngressOnly(ctx, cli.Options{}, os.Args[1:], err); handled {
			return code
		}
		result := envelope.FromError(err)
		var out io.Writer = os.Stdout
		if isMCP(os.Args[1:]) || len(os.Args) > 1 && os.Args[1] == runtime.ExecutorArgument {
			out = os.Stderr
		}
		_ = json.NewEncoder(out).Encode(result)
		return envelope.ExitCode(result.Error.Code)
	}
	defer services.Close()
	if handled, err := host.ServeInternalExecutor(ctx, os.Args[1:], services); handled {
		if err != nil {
			return envelope.ExitCode(envelope.FromError(err).Error.Code)
		}
		return 0
	}

	opts := cli.Options{
		Gateway: services.Gateway,
		Host:    services,
		MCPMode: isMCP(os.Args[1:]),
	}
	return cli.Run(ctx, opts, os.Args[1:])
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
