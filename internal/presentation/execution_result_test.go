package presentation

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"testing"
)

func TestExecutionResultBindingAndWhitelist(t *testing.T) {
	g := ports.Generation(2)
	b := ports.RunBinding{Task: ports.TaskBinding{ID: "task", Generation: &g}, RunID: "run", Attempt: 3}
	result := ports.ExecutionResult{TaskID: "task", RunID: "run", Attempt: 3, Generation: &g, ProductID: "product", Base: "abc123", Summary: "Completed work", Files: []string{"src/main.go", "../private"}, Checks: []string{"passed", "invented"}, Risks: []string{"Remaining risk", "token=private"}}
	view := ports.StatusView{Task: ports.TaskSummary{Task: b.Task}, Run: &ports.RunRecord{Binding: b, State: ports.RunSettled}, Document: json.RawMessage(`{"product":{"product_id":"product"}}`)}
	view.Execution.Current = true
	bind := func() {
		view.Run.Stage, _ = json.Marshal(map[string]any{"run_id": "run", "turn": 3, "execution_result": result})
	}
	bind()
	got := publicExecutionResult(view)
	if got == nil || len(got.Files) != 1 || got.Omitted != 1 || len(got.Checks) != 1 || len(got.Risks) != 1 {
		t.Fatalf("projection: %+v", got)
	}
	for _, mutate := range []func(){func() { result.TaskID = "other" }, func() { result.RunID = "old" }, func() { result.Attempt++ }, func() { result.ProductID = "old" }, func() { result.Generation = nil }} {
		saved := result
		mutate()
		bind()
		if publicExecutionResult(view) != nil {
			t.Fatal("mismatched evidence exposed")
		}
		result = saved
	}
	bind()
	view.Execution.Current = false
	if publicExecutionResult(view) != nil {
		t.Fatal("noncurrent evidence exposed")
	}
}
