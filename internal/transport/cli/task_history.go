package cli

import (
	"context"
	"flag"
	"fmt"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

var historyCommands = []string{"withdraw", "supersede", "archive", "restore", "history", "retire", "prune"}

func runTaskHistory(ctx context.Context, opts Options, command string, argv []string) int {
	usage := func() int { return emit(opts, envelope.Fail(ports.ErrUsage, "", nil)) }
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	var reason, by, key, token, listCursor string
	var cursor int64
	var restore, dryRun bool
	var limit int
	switch command {
	case "prune":
		fs.BoolVar(&dryRun, "dry-run", false, "preview without deleting")
		fs.StringVar(&listCursor, "cursor", "", "task cursor from the previous page")
		fs.IntVar(&limit, "limit", 20, "tasks per page, from 1 to 100")
	case "retire":
		fs.StringVar(&token, "confirm", "", "revalidate and retire the checkout reviewed with this token")
		fs.StringVar(&reason, "reason", "operator retirement", "short operator reason, kept in the audit receipt")
	case "history":
		fs.Int64Var(&cursor, "cursor", 0, "receipt cursor from the previous page")
		fs.IntVar(&limit, "limit", 50, "receipts per page, from 1 to 100")
	default:
		fs.StringVar(&reason, "reason", "", "short operator reason")
		fs.StringVar(&key, "request-id", "", "optional idempotency key")
		if command == "supersede" {
			fs.StringVar(&by, "by", "", "replacement task in the same repository")
		}
		if command == "archive" {
			fs.BoolVar(&restore, "restore", false, "restore normal task visibility")
		}
	}
	fs.Usage = func() {
		target := " TASK_ID"
		if command == "prune" {
			target = ""
		}
		_, _ = fmt.Fprintf(opts.Err, "Usage: ato %s%s [options]\n", command, target)
		fs.PrintDefaults()
	}
	if len(argv) == 1 && slices.Contains([]string{"--help", "-h"}, argv[0]) {
		fs.Usage()
		return 0
	}
	var id ports.TaskID
	if command != "prune" {
		if len(argv) == 0 || !contract.ValidID(argv[0], "task") {
			return usage()
		}
		id, argv = ports.TaskID(argv[0]), argv[1:]
	}
	if err := fs.Parse(argv); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return usage()
	}
	var taskCursor *ports.TaskID
	if listCursor != "" {
		if !contract.ValidID(listCursor, "task") {
			return usage()
		}
		value := ports.TaskID(listCursor)
		taskCursor = &value
	}
	var page ports.InputPage
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "cursor" && command == "history" {
			page.Cursor = &cursor
		}
	})
	page.Limit = &limit
	confirm := ports.SHA256(token)
	confirmSet := false
	fs.Visit(func(f *flag.Flag) {
		confirmSet = confirmSet || f.Name == "confirm"
	})
	if command == "prune" && !dryRun || confirmSet && !contract.ValidSHA(confirm) {
		return usage()
	}

	caller := auth.LocalCaller()
	readonly := command == "prune" || command == "history" || command == "retire" && confirm == ""
	var h *host.TaskHistoryHost
	var err error
	layout := host.LayoutFromEnv()
	if layout.Embedded() && command != "retire" && command != "prune" {
		h, err = host.OpenEnrolledHistory(ctx, opts.Host)
	} else {
		h, err = host.OpenTaskHistory(ctx, layout, caller, readonly)
	}
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer h.Close()
	switch command {
	case "prune":
		result, err := h.Prune(ctx, caller, taskCursor, limit)
		return emitValue(opts, result, err)
	case "retire":
		result, err := h.Retire(ctx, caller, id, ports.TaskRetirementConfirmation{Token: confirm, Actor: caller.Principal, Reason: reason})
		return emitValue(opts, ports.TaskRetirementPage{Items: result}, err)
	case "history":
		result, err := h.TaskHistory(ctx, caller, id, page)
		return emitValue(opts, result, err)
	default:
		req := ports.TaskHistoryRequest{Task: id, Action: ports.TaskHistoryAction(command), By: ports.TaskID(by), Reason: reason}
		if key != "" {
			value := ports.RequestKey(key)
			req.Key = &value
		}
		if restore {
			req.Action = ports.HistoryRestore
		}
		result, err := h.Apply(ctx, caller, req)
		return emitValue(opts, result, err)
	}
}
