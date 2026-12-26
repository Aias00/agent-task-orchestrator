// Checks PostgreSQL fixture IPC admission for matrix runs.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	pg "github.com/Aias00/agent-task-orchestrator/internal/testfixture/postgres"
)

func run(ctx context.Context) error {
	check := flag.Bool("check", false, "check fixture IPC admission")
	flag.Parse()
	if err := pg.CheckIPC(ctx); err != nil {
		return err
	}
	if !*check {
		return fmt.Errorf("only --check is supported")
	}
	return nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
