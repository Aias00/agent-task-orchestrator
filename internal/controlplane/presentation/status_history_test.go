package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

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

func TestPublicReviewDeltaAndBlockedPage(t *testing.T) {
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001"}
	view := ports.StatusView{Task: ports.TaskSummary{Task: task, State: "blocked"}, Execution: ports.ExecutionView{Current: true}, Run: &ports.RunRecord{Binding: ports.RunBinding{Task: task}}}
	view.Run.Stage = json.RawMessage(`{"review_blockers":{"new":2,"repeated":1,"no_longer_reported":3,"text":"private"}}`)
	if got := string(publicStage(view, nil)["review_blockers"]); got != `{"new":2,"repeated":1,"no_longer_reported":3}` {
		t.Fatal(got)
	}
	view.Execution.Current = false
	if publicStage(view, nil) != nil {
		t.Fatal("stale run")
	}
	page := New().TaskList(ports.TaskList{Authority: ports.ClusterAuthority, Tasks: []ports.TaskSummary{view.Task, {State: "completed"}}, HasMore: true})
	if ids, ok := page["blocked_on_page"].([]ports.TaskID); !ok || len(ids) != 1 || ids[0] != task.ID || page["has_more"] != true {
		t.Fatalf("page %v", page)
	}
}

func TestPublicReadOnlyFailureRequiresSettledRun(t *testing.T) {
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000001"}
	reason := ports.ErrorCode("MUTATION_VIOLATION")
	run := &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: "run-1"}, State: ports.RunSettled,
		FinishedAt: new(time.Now()), Outcome: new("blocked"), Reason: &reason}
	view := ports.StatusView{Task: ports.TaskSummary{Task: task, State: "blocked", Blocker: &reason}, Execution: ports.ExecutionView{Current: true}, Run: run}
	run.Stage = json.RawMessage(`{"run_id":"run-1","state":"blocked","notice_evidence":{"reason":"MUTATION_VIOLATION","read_only_failure":"missing_witness"}}`)
	if got := string(publicStage(view, nil)["read_only_failure"]); got != `"missing_witness"` {
		t.Fatal(got)
	}
	run.Binding.RunID = "run-2"
	if publicStage(view, nil)["read_only_failure"] != nil {
		t.Fatal("stale witness")
	}
	run.Binding.RunID = "run-1"
	run.Stage = json.RawMessage(strings.Replace(string(run.Stage), "missing_witness", "private", 1))
	if publicStage(view, nil)["read_only_failure"] != nil {
		t.Fatal("unrecognized witness")
	}
}

func TestRunHistorySeparatesBlockedAndExecutionIntervals(t *testing.T) {
	doc := map[string]any{}
	mergeHistoryDocument(doc, map[string]json.RawMessage{"run_history": json.RawMessage(`[
 {"run_id":"run-00000000000000000000000000000001","phase":"settled","outcome":"blocked","created_at":10,"settled_at":15},
 {"run_id":"run-00000000000000000000000000000002","phase":"settled","outcome":"completed","created_at":115,"owner_at":117,"first_worker_at":120,"settled_at":125},
 {"run_id":"run-00000000000000000000000000000003","phase":"running","created_at":126,"owner_at":123,"first_worker_at":122}]`)})
	rows := doc["run_history"].([]map[string]any)
	if rows[1]["since_blocked_seconds"] != 100.0 || rows[1]["time_to_owner_seconds"] != 2.0 || rows[1]["time_to_first_worker_seconds"] != 5.0 || rows[1]["run_elapsed_seconds"] != 10.0 {
		t.Fatal(rows)
	}
	if rows[2]["owner_at"] != nil || rows[2]["first_worker_at"] != nil || rows[2]["since_blocked_seconds"] != nil || rows[0]["time_to_first_worker_seconds"] != nil {
		t.Fatal(rows)
	}
}
