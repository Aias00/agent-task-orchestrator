package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestSourceOverviewDecodeFailureIsOneEnvelope(t *testing.T) {
	for _, row := range []map[string]any{
		{"task_source": "desk", "kind": "standalone", "task_id": "task-00000000000000000000000000000001", "activity": true},
		{"task_source": "team", "source": "parent_checkpoint", "activity": "quiet"},
	} {
		var out bytes.Buffer
		exit := emitOverview(Options{Out: &out}, envelope.OK(row), false, "desk")
		var result envelope.Result
		if exit != envelope.ExitCode(ports.ErrInternal) || json.Unmarshal(out.Bytes(), &result) != nil ||
			result.Error == nil || result.Error.Code != ports.ErrInternal {
			t.Fatalf("invalid overview error output: %d %s", exit, out.String())
		}
	}
}
