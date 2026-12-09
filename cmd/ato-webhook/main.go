package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/chatbot"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			flags := flag.NewFlagSet("serve", flag.ContinueOnError)
			config := flags.String("config", "", "webhook configuration JSON")
			if err := flags.Parse(args[1:]); err != nil {
				return err
			}
			if *config != "" && flags.NArg() == 0 {
				return webhook.ServeWithOptions(ctx, *config, webhook.ServeOptions{Chat: chatbot.New})
			}
		case "status":
			flags := flag.NewFlagSet("status", flag.ContinueOnError)
			dir := flags.String("state-dir", "", "absolute webhook state directory")
			key := flags.String("key", "", "optional webhook idempotency key")
			if err := flags.Parse(args[1:]); err != nil {
				return err
			}
			if *dir != "" && flags.NArg() == 0 {
				query, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				rows, err := webhook.ReadStatus(query, *dir, *key)
				if err != nil {
					return err
				}
				return json.NewEncoder(os.Stdout).Encode(rows)
			}
		}
	}
	return errors.New("usage: ato-webhook serve --config FILE | ato-webhook status --state-dir DIR [--key KEY]")
}
