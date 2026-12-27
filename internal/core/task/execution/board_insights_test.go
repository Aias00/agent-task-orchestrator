package execution

import (
	"reflect"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestExecutionBoardAggregateDistinctTasksAndInboxEligibility(t *testing.T) {
	var insights BoardInsights
	project := ports.ProjectID("project-fixture")
	question := ports.ExecutionCard{
		ExecutionBinding: ports.ExecutionBinding{TaskID: "task-question"},
		Kind:             ports.ChildTask, DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleHuman,
		AssignedToMe: true, AllowedActions: []string{"answer"},
		Questions: []ports.ExecutionQuestionRef{{OccurrenceID: "question-one"}, {OccurrenceID: "question-two"}},
	}
	insights.Add(&project, question)
	insights.Add(&project, question)
	manual := question
	manual.TaskID, manual.Kind, manual.DisplayPhase = "task-final", ports.FinalTask, ports.PhaseAwaitingAcceptance
	insights.Add(&project, manual)
	legacy := question
	legacy.TaskID, legacy.Kind, legacy.Questions = "task-standalone", ports.StandaloneTask, []ports.ExecutionQuestionRef{{}}
	insights.Add(nil, legacy)
	bookkeeping := question
	bookkeeping.TaskID, bookkeeping.Responsible = "task-other", ports.ResponsibleController
	bookkeeping.AllowedActions = []string{"inspect"}
	insights.Add(&project, bookkeeping)

	want := &ports.ExecutionBoardInsights{
		Matching: []ports.ExecutionInsightsBucket{
			{DisplayPhase: ports.PhaseAwaitingAcceptance, Responsible: ports.ResponsibleHuman, Count: 1},
			{DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleController, Count: 1},
			{DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleHuman, Count: 2},
		},
		Standalone: []ports.ExecutionInsightsBucket{{DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleHuman, Count: 1}},
		Inbox:      []ports.ExecutionInsightsBucket{{DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleHuman, Count: 1}},
	}
	if got := insights.Result(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected aggregate %+v", got)
	}
}
