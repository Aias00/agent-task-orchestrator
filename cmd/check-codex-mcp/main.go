// Command check-codex-mcp verifies a captured native Codex MCP campaign.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/nativeevidence"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("check-codex-mcp", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("verify-evidence", "", "directory containing the captured manifest and artifacts")
	source := flags.String("source-root", ".", "checkout containing the Python collector and its sources")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if *dir == "" || flags.NArg() != 0 {
		flags.Usage()
		return 2
	}
	if err := nativeevidence.Verify(ctx, *source, *dir); err != nil {
		fmt.Fprintln(stderr, "Qualification failed:", err)
		return 1
	}
	fmt.Fprintln(stdout, "Native Codex evidence verified (stdio, HTTP, exact replay, real worker, synthetic lifecycle, cleanup).")
	return 0
}
