package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestForegroundRetryTraceHidesRepairDetails(t *testing.T) {
	const retry = `{"source_run":"run-00000000000000000000000000000001","repair_checks":[{"item_id":"R1","path":"private/path","observation":"private text"}]}`
	for kind, raw := range map[string]string{
		"run_prepared":  `{"review_retry":` + retry + `}`,
		"review_failed": `{"retry":` + retry + `,"code":"INVALID_PROTOCOL","format_attempts":3}`,
	} {
		detail := string(publicTraceDetail(ports.Event{Kind: kind, Detail: []byte(raw)}))
		if !json.Valid([]byte(detail)) || strings.Contains(detail, "private") || strings.Contains(detail, "repair_checks") || !strings.Contains(detail, "source_run") ||
			kind == "review_failed" && !strings.Contains(detail, `"format_attempts":3`) {
			t.Errorf("%s: %s", kind, detail)
		}
	}
}

func TestForegroundHandoffRequiresCurrentSettledRun(t *testing.T) {
	reason := ports.ErrExecutionUnknown
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001"}
	view := ports.StatusView{Task: ports.TaskSummary{Task: task, Blocker: &reason, State: "blocked"}, Run: &ports.RunRecord{State: ports.RunSettled, Binding: ports.RunBinding{Task: task, RunID: "run-00000000000000000000000000000001"}}}
	if foregroundHandoff(view, nil, nil) != nil {
		t.Fatal("stale execution was current")
	}
	view.Execution.Current = true
	if foregroundHandoff(view, nil, nil) == nil {
		t.Fatal("missing unknown reconciliation")
	}
	view.Run.State = ports.RunRunning
	if foregroundHandoff(view, nil, nil) != nil {
		t.Fatal("live run was settled")
	}
	view.Run.State = ports.RunSettled
	view.Run.Binding.RunID = ""
	if foregroundHandoff(view, nil, nil) != nil {
		t.Fatal("unbound execution was current")
	}
}
