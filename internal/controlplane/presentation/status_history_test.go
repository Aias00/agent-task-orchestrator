package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStatusRedactsHistoricalCheckpointRunAndDispatch(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", root)
	task := ports.TaskID("task-00000000000000000000000000000001")
	result := New().Status(ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: task}, State: "blocked"},
		Execution: ports.ExecutionView{Source: "cluster_snapshot"},
		Document:  json.RawMessage(`{"run_history":[{"run_id":"run-00000000000000000000000000000001","kind":"resume","phase":"settled","created_at":1.25,"pid_identity":"hidden","worker_timed_out":true}],"execution_uncertainty":{"event_id":42,"run_id":"run-00000000000000000000000000000001","source":"host_checks","dispatch_kind":"verification_dispatch_open","execution":"unknown","argv":["private-command"],"recovery_token":"private-token"}}`)})
	wire, err := json.Marshal(result)
	if err != nil || !strings.Contains(string(wire), `"created_at":1.25`) || !strings.Contains(string(wire), `"event_id":42`) ||
		!strings.Contains(string(wire), `"worker_timed_out":true`) {
		t.Fatalf("historical status %s %v", wire, err)
	}
	for _, private := range []string{"pid_identity", "hidden", "private-command", "private-token"} {
		if strings.Contains(string(wire), private) {
			t.Fatalf("historical status exposed %q", private)
		}
	}
}
