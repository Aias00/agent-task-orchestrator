package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func runNode(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 {
		printNodeUsage(opts.Err)
		return envelope.ExitCode(ports.ErrUsage)
	}
	switch argv[0] {
	case "serve":
		return runNodeServe(ctx, opts, argv[1:])
	case "health", "validate":
		return emit(opts, envelope.Fail(ports.ErrUnsupportedCapability,
			"Node operations require cluster.BindNode; configure ATO_CLUSTER_ID, ATO_NODE_ID, and node journal.", nil))
	default:
		printNodeUsage(opts.Err)
		return envelope.ExitCode(ports.ErrUsage)
	}
}

func runNodeServe(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("node serve", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var host, port, token string
	fs.StringVar(&host, "host", "127.0.0.1", "")
	fs.StringVar(&port, "port", "8799", "")
	fs.StringVar(&token, "controller-token", "", "")
	_ = fs.Parse(argv)
	if opts.Host == nil || opts.Host.Node == nil {
		return emit(opts, envelope.Fail(ports.ErrClusterTaskConfigRequired,
			"Execution node not bound; integration must call cluster.BindNode with bundle, PG mirror and runtime host.", nil))
	}
	handler := opts.Host.NodeRPC
	if token != "" {
		handler.ControllerToken = token
	}
	handler.AllowedHosts = map[string]bool{netJoin(host, port): true, host + ":" + port: true}
	srv := &http.Server{Addr: netJoin(host, port), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == cluster.NodeRPCPath {
			handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope.OK(map[string]any{"protocol": cluster.RPCVersion, "path": cluster.NodeRPCPath}))
	})}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return envelope.ExitCode(ports.ErrInternal)
	}
	return 0
}

func printNodeUsage(w interface{ Write([]byte) (int, error) }) {
	_, _ = fmt.Fprintln(w, "ato node: execution node HTTP (Go /node/v2/rpc — not wire-compatible with Python /node/v1/rpc)")
	_, _ = fmt.Fprintln(w, "  serve --controller-token <bearer>")
}
