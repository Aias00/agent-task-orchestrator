package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform/probe"
)

func runWorkerProbe(ctx context.Context, opts Options, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(opts.Err, "expected unix, loopback or darwin-pg-ipc")
		return 2
	}
	seen := map[string]bool{}
	code := 0
	for _, capability := range args {
		if seen[capability] {
			continue
		}
		seen[capability] = true
		var err error
		switch capability {
		case "darwin-pg-ipc":
			err = platformprobe.CheckIPCSandbox()
		case "unix", "loopback":
			err = platformprobe.CheckSocket(ctx, capability)
		default:
			fmt.Fprintln(opts.Err, "unknown capability:", capability)
			return 2
		}
		result := map[string]any{"capability": capability, "ok": err == nil, "error": nil}
		if err != nil {
			result["error"] = err.Error()
			code = 1
		}
		if err := json.NewEncoder(opts.Out).Encode(result); err != nil {
			return 1
		}
	}
	return code
}
