package parent

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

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
