package validate

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStallArguments(t *testing.T) {
	args := map[string]any{"task_id": "task-0123456789abcdef0123456789abcdef", "child_task_id": "task-1123456789abcdef0123456789abcdef", "section": "stall_diagnosis"}
	for _, run := range []string{"", "run-0123456789abcdef0123456789abcdef"} {
		if run != "" {
			args["run_id"] = run
		}
		for _, cluster := range []bool{false, true} {
			if _, err := MCPArguments(ports.OpEvidence, args, cluster); err != nil {
				t.Fatal(err)
			}
		}
		for key, value := range map[string]any{"cursor": 1, "limit": 10, "trace_version": 1, "event_id": 2, "attempt": 1, "stat": false, "check_history": false, "wait_seconds": 0, "group_id": 1, "review_section": "findings", "member_id": "x", "event_kinds": []string{}} {
			args[key] = value
			if _, err := Arguments(ports.OpEvidence, args); err == nil {
				t.Errorf("accepted %s", key)
			}
			delete(args, key)
		}
	}
}
