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

func TestRestrictedParentIncludesNoMemberOrFinalAnswers(t *testing.T) {
	parent := ports.TaskBinding{ID: "task-00000000000000000000000000000001", Kind: ports.ParentTask}
	member := func(id ports.TaskID, kind ports.TaskKind) ports.ChildSnapshot {
		run := ports.RunID("run-00000000000000000000000000000001")
		generation := ports.Generation(2)
		task := ports.TaskBinding{ID: id, Kind: kind, Generation: &generation, ParentID: &parent.ID}
		return ports.ChildSnapshot{
			Task: task, RunID: &run, Generation: generation, State: "waiting_input",
			Observation: &ports.StatusView{
				Task:      ports.TaskSummary{Task: task, State: "waiting_input"},
				Run:       &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: run}, State: ports.RunSettled},
				Execution: ports.ExecutionView{Current: true, Source: "local_task"},
				Document:  json.RawMessage(`{"pending":[{"question":"private-question"}]}`),
			},
		}
	}
	view := ports.StatusView{Task: ports.TaskSummary{Task: parent, State: "waiting_input"},
		Parent: &ports.ParentSnapshot{Task: parent,
			Children: []ports.ChildSnapshot{member("task-00000000000000000000000000000002", ports.ChildTask)},
			Final:    member("task-00000000000000000000000000000003", ports.FinalTask)}}
	p := New()
	readOnly, err := json.Marshal(p.StatusWithoutAnswers(view))
	if err != nil || strings.Contains(string(readOnly), "private-question") || strings.Count(string(readOnly), `"pending_restricted":true`) != 4 {
		t.Fatalf("bad projection of children or final member: %v %s", err, readOnly)
	}
	allowed, err := json.Marshal(p.Status(view))
	if err != nil || strings.Count(string(allowed), "private-question") != 4 {
		t.Fatal("the original parent observations were modified")
	}
}
