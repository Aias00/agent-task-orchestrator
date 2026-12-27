package presentation

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
	// Keep the stage turn and report attempt at 3. Only the current
	// binding or the product's owner changes.
	for _, tc := range []struct {
		name    string
		attempt ports.Attempt
		run     string
		want    bool
	}{
		{"matching binding", 3, "run", true},
		{"unknown legacy attempt", 0, "run", true},
		{"newer attempt", 4, "run", false},
		{"same product from another run", 3, "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, run := view, *view.Run
			run.Binding.Attempt = tc.attempt
			current.Run = &run
			current.Document, _ = json.Marshal(map[string]any{"product": map[string]string{"product_id": "product", "run_id": tc.run}})
			if got := publicExecutionResult(current); (got != nil) != tc.want {
				t.Fatalf("result = %+v, want visible = %v", got, tc.want)
			}
		})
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

func TestExecutionResultPreservesProseAndRelativePaths(t *testing.T) {
	const summary = "Git history now shows the correct branch."
	b := ports.RunBinding{Task: ports.TaskBinding{ID: "task"}, RunID: "run", Attempt: 3}
	result := ports.ExecutionResult{
		TaskID: b.Task.ID, RunID: b.RunID, Attempt: b.Attempt, ProductID: "product",
		Summary: summary, Base: "abc123", FilesKnown: true,
		Files: []string{"internal/git/file.go", "/private/synthetic.txt", "token=synthetic"},
	}
	stage, err := json.Marshal(map[string]any{"run_id": b.RunID, "turn": b.Attempt, "execution_result": result})
	if err != nil {
		t.Fatal(err)
	}
	view := ports.StatusView{
		Task:     ports.TaskSummary{Task: b.Task},
		Run:      &ports.RunRecord{Binding: b, State: ports.RunSettled, Stage: stage},
		Document: json.RawMessage(`{"product":{"product_id":"product","run_id":"run"}}`),
	}
	view.Execution.Current = true
	got := publicExecutionResult(view)
	if got == nil {
		t.Fatal("missing result")
	}
	if got.Summary != summary {
		t.Errorf("summary = %q, want %q", got.Summary, summary)
	}
	if len(got.Files) != 1 || got.Files[0] != result.Files[0] || got.Omitted != 2 {
		t.Errorf("files = %q, omitted = %d", got.Files, got.Omitted)
	}
}
