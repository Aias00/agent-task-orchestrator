package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func runParentRetirement(ctx context.Context, opts Options, argv []string) int {
	fs := flag.NewFlagSet("retire-worktrees", flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	fs.Usage = func() {
		_, _ = io.WriteString(opts.Err, "Usage: ato project retire-worktrees PARENT_ID [--confirm TOKEN ...]\n")
		fs.PrintDefaults()
	}
	var tokens []ports.SHA256
	fs.Func("confirm", "Retirement token from the dry-run report. Repeat to select more checkouts.", func(value string) error {
		token := ports.SHA256(value)
		if !contract.ValidSHA(token) || slices.Contains(tokens, token) {
			return fmt.Errorf("invalid or repeated retirement token")
		}
		tokens = append(tokens, token)
		return nil
	})
	if len(argv) == 1 && (argv[0] == "--help" || argv[0] == "-h") {
		fs.Usage()
		return 0
	}
	if len(argv) == 0 || !contract.ValidID(argv[0], "task") {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if err := fs.Parse(argv[1:]); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	report, err := host.RetireParentWorktrees(ctx, host.LayoutFromEnv(), auth.LocalCaller(), ports.TaskID(argv[0]), tokens)
	return emitValue(opts, report, err)
}
