package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func runTaskGoal(ctx context.Context, opts Options, argv []string) int {
	usage := func() {
		_, _ = fmt.Fprintln(opts.Err, "Usage: ato goal show TASK_ID\n       ato goal link TASK_ID (--after PREVIOUS_TASK_ID | --with RELATED_TASK_ID) [--covers ORIGINAL_ID=TASK_CRITERION_ID]...")
	}
	bad := func() int { return emit(opts, envelope.Fail(ports.ErrUsage, "", nil)) }
	if len(argv) == 1 && (argv[0] == "--help" || argv[0] == "-h") {
		usage()
		return 0
	}
	if len(argv) < 2 || (argv[0] != "show" && argv[0] != "link") || !contract.ValidID(argv[1], "task") {
		return bad()
	}
	cmd, id := argv[0], ports.TaskID(argv[1])
	fs := flag.NewFlagSet("goal "+cmd, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	fs.Usage = usage
	var previous, related string
	var covers []ports.TaskGoalMapping
	if cmd == "link" {
		fs.StringVar(&previous, "after", "", "continue a previous task")
		fs.StringVar(&related, "with", "", "associate without replacing current evidence")
		fs.Func("covers", "original criterion ID and task criterion ID", func(raw string) error {
			original, local, ok := strings.Cut(raw, "=")
			if !ok || original == "" || local == "" || len(covers) == ports.TaskGoalMappingLimit {
				return fmt.Errorf("expected up to %d ORIGINAL_ID=TASK_CRITERION_ID mappings", ports.TaskGoalMappingLimit)
			}
			covers = append(covers, ports.TaskGoalMapping{Original: original, Local: local})
			return nil
		})
	}
	if err := fs.Parse(argv[2:]); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return bad()
	}
	kind := ports.GoalContinues
	if cmd == "link" {
		if (previous == "") == (related == "") {
			return bad()
		}
		if related != "" {
			kind, previous = ports.GoalRelated, related
		}
		if !contract.ValidID(previous, "task") {
			return bad()
		}
	}
	caller := auth.LocalCaller()
	h, err := host.OpenTaskHistory(ctx, host.LayoutFromEnv(), caller, cmd == "show")
	if err != nil {
		return emit(opts, envelope.FromError(err))
	}
	defer h.Close()
	if cmd == "show" {
		result, err := h.TaskGoal(ctx, caller, id)
		return emitValue(opts, result, err)
	}
	result, err := h.LinkTaskGoal(ctx, caller, id, ports.TaskID(previous), kind, covers)
	return emitValue(opts, result, err)
}
