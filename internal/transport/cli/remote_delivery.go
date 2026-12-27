package cli

import (
	"context"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func runRemoteDelivery(ctx context.Context, opts Options, args []string) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(opts.Out, "Usage: ato project remote-delivery intent TASK_ID refs/heads/BRANCH")
		fmt.Fprintln(opts.Out, "       ato project remote-delivery reconcile TASK_ID refs/heads/BRANCH REQUEST_ID")
		return 0
	}
	if opts.Host == nil || opts.Host.App == nil || len(args) < 3 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	var key string
	switch {
	case args[0] == "intent" && len(args) == 3:
	case args[0] == "reconcile" && len(args) == 4 && args[3] != "":
		key = args[3]
	default:
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	out, err := opts.Host.App.RemoteDelivery(ctx, auth.LocalCaller(), ports.TaskID(args[1]), args[2], key)
	return emitValue(opts, out, err)
}
