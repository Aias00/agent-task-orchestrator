package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestPublicStageConvergence(t *testing.T) {
	view := ports.StatusView{Run: &ports.RunRecord{Binding: ports.RunBinding{RunID: "current"}, State: ports.RunRunning}}
	view.Execution.Current = true
	sample := map[string]any{"observed_at": time.Now(), "action": "handoff_requested", "unchanged_seconds": 1200, "private": "secret-command"}
	fields := map[string]any{"stage_id": "implement", "convergence": sample, "run_id": "current"}
	for _, mode := range []string{"valid", "foreign", "unrecognized"} {
		if mode == "foreign" {
			fields["run_id"] = "prior"
		} else {
			fields["run_id"] = "current"
		}
		if mode == "unrecognized" {
			sample["action"] = "secret-command"
		}
		view.Run.Stage, _ = json.Marshal(fields)
		out := publicStage(view, nil)
		raw := string(out["convergence"])
		if (raw != "") != (mode == "valid") || strings.Contains(raw, "secret-command") {
			t.Fatalf("%s leaked or missing evidence %s", mode, raw)
		}
	}
}
