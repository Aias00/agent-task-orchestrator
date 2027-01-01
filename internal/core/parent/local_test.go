package parent

import (
	"context"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestActionableNoticeSignalChildReviewReceipt(t *testing.T) {
	run, generation := ports.RunID("run-member"), ports.Generation(3)
	child := ports.TaskBinding{ID: "task-member", Generation: &generation}
	member := ports.ChildSnapshot{Task: child, RunID: &run, Generation: generation, State: "running"}
	ex := ports.ChildExecution{Child: member}
	check := ports.CheckExecution{Task: child.ID, Run: run, Attempt: 1, Generation: &generation,
		Result: &ports.CheckExecutionResult{Passed: true, Event: 23}}
	status := ports.StatusView{Run: &ports.RunRecord{Binding: ports.RunBinding{RunID: run}, State: ports.RunRunning,
		Stage: []byte(`{"stage_id":"review","run_id":"run-member","turn":1}`)},
		Execution: ports.ExecutionView{Current: true, Activity: ports.ObservationWitnessed, CheckProgress: &ports.CheckProgress{LastSettled: &check}}}
	backend := LocalBackend{Store: childStatusStore{row: ports.TaskRecord{
		Origin: ports.SubmissionOrigin{Kind: "child_task"}, Worktree: &ports.Worktree{Path: string(generationCheckout(ex, generation))},
	}}, Runtime: childStatusRuntime{status: status}}
	read := func(want ports.ProductID, bound bool) {
		t.Helper()
		report, err := backend.QueryChild(t.Context(), ex)
		if err != nil {
			t.Fatal(err)
		}
		proof := record.Get[ports.MemberNoticeCheck](reportFields(report), "notice_check")
		if noticeCheckBinds(proof, member, report) != bound || proof.Product != want {
			t.Fatalf("receipt projection: %+v, want product %s, bound=%v", proof, want, bound)
		}
	}
	read("", true)
	check.Product = new(ports.ProductID("invalid"))
	read("", true)
	for _, digit := range []string{"a", "b"} {
		id := ports.ProductID("product-" + strings.Repeat(digit, 64))
		check.Product = &id
		read(id, true)
	}
	check.Generation = new(ports.Generation(2))
	read("", false)
	check.Generation, check.Run = &generation, "run-old"
	read("", false)
	check.Run, check.Attempt = run, 2
	read("", false)
	check.Attempt, status.Execution.CheckProgress.Current = 1, &ports.CheckExecution{Attempt: 2}
	read("", false)
}

type childStatusStore struct {
	ChildStore
	row ports.TaskRecord
}

func (s childStatusStore) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	return s.row, nil
}

type childStatusRuntime struct {
	ChildRuntime
	status ports.StatusView
}

func (r childStatusRuntime) Inspect(context.Context, ports.TaskBinding) (ports.StatusView, bool, error) {
	return r.status, true, nil
}

func TestQueryChildRetriesConcurrentSettlement(t *testing.T) {
	child := ports.TaskBinding{ID: "task-fixture"}
	revision := ports.Revision(2)
	backend := LocalBackend{
		Store: childStatusStore{row: ports.TaskRecord{
			Revision: 1,
			Origin:   ports.SubmissionOrigin{Kind: "child_task"},
			Worktree: &ports.Worktree{Path: string(child.ID)},
		}},
		Runtime: childStatusRuntime{status: ports.StatusView{
			Task:         ports.TaskSummary{Task: child, State: "completed"},
			TaskRevision: &revision,
			Run:          &ports.RunRecord{State: ports.RunSettled},
		}},
	}
	report, err := backend.QueryChild(t.Context(), ports.ChildExecution{Child: ports.ChildSnapshot{Task: child}})
	if err == nil || contract.PublicError(err).Code != ports.ErrBusy {
		t.Fatalf("concurrent settlement should be retried, got report %+v and error %v", report, err)
	}
}
