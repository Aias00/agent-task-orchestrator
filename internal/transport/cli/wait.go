package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func waitFlags(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(opts.Err, "Usage: ato wait TASK_ID... [--all] [--until STATE,...] [--timeout DURATION]")
		fs.PrintDefaults()
	}
	all := fs.Bool("all", false, "Wait for every selected task.")
	timeout := fs.Duration("timeout", time.Minute, "Maximum wait duration, up to 10m.")
	var req host.WaitTasksRequest
	fs.Func("until", "Wait for any of these comma-separated states.", func(value string) error {
		for _, state := range strings.Split(value, ",") {
			req.Until = append(req.Until, ports.TaskState(strings.TrimSpace(state)))
		}
		return nil
	})
	for len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		req.TaskIDs = append(req.TaskIDs, ports.TaskID(argv[0]))
		argv = argv[1:]
	}
	if err := fs.Parse(argv); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	for _, id := range fs.Args() {
		req.TaskIDs = append(req.TaskIDs, ports.TaskID(id))
	}
	if *timeout <= 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	req.Timeout = *timeout
	if *all {
		req.Mode = "all"
	}
	if err := req.Validate(); err != nil {
		return emit(opts, envelope.FromError(err))
	}
	services := opts.Host
	if services == nil {
		var err error
		services, err = host.BootstrapReadOnly(ctx)
		if err != nil {
			return emit(opts, envelope.FromError(err))
		}
		defer services.Close()
	}
	result, err := services.WaitForTasks(ctx, auth.LocalCaller(), req)
	return emitValue(opts, result, err)
}
