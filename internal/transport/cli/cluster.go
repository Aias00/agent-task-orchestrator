package cli

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func runCluster(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		printClusterUsage(opts.Err)
		return envelope.ExitCode(ports.ErrUsage)
	}
	switch argv[0] {
	case "mcp":
		return runMCP(ctx, opts, argv[1:])
	case "serve":
		return runClusterServe(ctx, opts, argv[1:])
	case "status", "list", "nodes":
		return emit(opts, envelope.Fail(ports.ErrClusterTaskConfigRequired,
			"Cluster controller wiring requires PostgreSQL authority (ATO_PG_DSN). Use local `ato status` against ATO_HOME.", nil))
	default:
		printClusterUsage(opts.Err)
		return envelope.ExitCode(ports.ErrUsage)
	}
}

func runClusterServe(ctx context.Context, opts Options, argv []string) int {
	if opts.Host != nil && opts.Host.Local == nil {
		return emit(opts, envelope.Fail(ports.ErrInvalidServerConfig, "No local tasks.db under ATO_HOME.", nil))
	}
	fs := flag.NewFlagSet("cluster serve", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var configPath, host, port string
	fs.StringVar(&configPath, "config", "", "")
	fs.StringVar(&host, "host", "127.0.0.1", "")
	fs.StringVar(&port, "port", "8788", "")
	_ = fs.Parse(argv)
	if configPath == "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if dsn := os.Getenv("ATO_PG_DSN"); dsn == "" {
		return emit(opts, envelope.Fail(ports.ErrClusterTaskConfigRequired, "Set ATO_PG_DSN before cluster serve.", nil))
	}
	return runServe(ctx, opts, []string{"--host", host, "--port", port, "--config", configPath})
}

func printClusterUsage(w interface{ Write([]byte) (int, error) }) {
	_, _ = fmt.Fprintln(w, "ato cluster: controller and shared task plane (requires PostgreSQL grants)")
	_, _ = fmt.Fprintln(w, "  serve --config <json>   REST/MCP with cluster authority")
	_, _ = fmt.Fprintln(w, "  mcp --stdio --config    MCP stdio with cluster principals")
}
