package execution

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestReviewOwnerAndCurrentDecision(t *testing.T) {
	run := ports.RunID("run-00000000000000000000000000000001")
	taskID := ports.TaskID("task-00000000000000000000000000000001")
	binding := ports.ExecutionBinding{TaskID: taskID, RunID: &run}
	facts := ports.ExecutionPhaseFacts{
		Kind: ports.StandaloneTask, RawStatus: "running",
		Technical:               &ports.ExecutionTechnicalFacts{ReviewerConfigured: true},
		ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: binding},
		Run:                     &ports.ExecutionRunObservation{ExecutionBinding: binding, Current: true, Active: true, Stage: "review"},
	}
	active := ProjectExecutionPhase(taskID, facts)
	if active.Review != "reviewing" || active.Responsible != ports.ResponsibleReviewer || active.NextStep != "Wait for the reviewer to finish the current round." {
		t.Fatalf("running review: %+v", active)
	}
	// The same reviewer can leave a question when settling the round.
	facts.RawStatus = "blocked"
	facts.Run.Active = false
	id := ports.RequestID("request-00000000000000000000000000000001")
	o := task.BindDecision(ports.DecisionOccurrence{TaskID: taskID, RunID: &run, Kind: ports.CommandAnswer, QuestionID: id})
	item := ports.ActionItem{Type: ports.ActionQuestion, ID: string(id), TaskID: taskID, RunID: &run, Freshness: "current", QuestionKind: ports.ReviewBudgetQuestion, Occurrence: &o}
	facts.Questions = []ports.ExecutionQuestion{{Item: item, CanAnswer: true}}
	blocked := ProjectExecutionPhase(taskID, facts)
	if blocked.Review != "awaiting_review_budget" || blocked.Responsible != ports.ResponsibleHuman ||
		len(blocked.Questions) != 1 || blocked.Questions[0].OccurrenceID != o.ID || blocked.NextStep == active.NextStep {
		t.Fatalf("open question: %+v", blocked)
	}
	facts.Questions[0].CanAnswer = false
	readOnly := ProjectExecutionPhase(taskID, facts)
	if readOnly.Review != blocked.Review || readOnly.NextStep != "Wait for an authorized person to review the request." ||
		readOnly.AssignedToMe || len(readOnly.Questions) != 0 {
		t.Fatalf("read-only review: %+v", readOnly)
	}
	facts.Questions[0].CanAnswer = true
	facts.Questions[0].Item.Freshness = "last_known"
	if stale := ProjectExecutionPhase(taskID, facts); stale.Review == blocked.Review || len(stale.Questions) > 0 {
		t.Fatalf("stale question: %+v", stale)
	}
}
