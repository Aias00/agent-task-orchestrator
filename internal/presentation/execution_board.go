package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation/execution"
)

func ProjectExecutionPhase(root ports.TaskID, facts ports.ExecutionPhaseFacts) ports.ExecutionCard {
	return execution.ProjectExecutionPhase(root, facts)
}

func ProjectExecutionBoard(snapshot ports.ExecutionBoardSnapshot) ports.ExecutionBoardPage {
	return execution.ProjectExecutionBoard(snapshot)
}

func ExecutionChildProgress(definition ports.ParentDefinition, visible []ports.ExecutionPhaseFacts) (passed, total int) {
	return execution.ExecutionChildProgress(definition, visible)
}

func MatchesExecutionBoardCard(query ports.ExecutionBoardQuery, card ports.ExecutionCard) bool {
	return execution.MatchesExecutionBoardCard(query, card)
}

func ExecutionTechnicalContract(spec ports.FrozenSpec) *ports.ExecutionTechnicalFacts {
	return execution.ExecutionTechnicalContract(spec)
}

func StandaloneExecutionPhaseFacts(task ports.TaskRecord, run *ports.RunID) ports.ExecutionPhaseFacts {
	return execution.StandaloneExecutionPhaseFacts(task, run)
}

func ParentExecutionPhaseFacts(parent ports.ParentSnapshot) ports.ExecutionPhaseFacts {
	return execution.ParentExecutionPhaseFacts(parent)
}

func MemberExecutionPhaseFacts(parent ports.ParentSnapshot, member ports.ChildSnapshot, repairAuthorized bool) ports.ExecutionPhaseFacts {
	return execution.MemberExecutionPhaseFacts(parent, member, repairAuthorized)
}

func ObserveExecutionRun(run ports.RunRecord, current bool) *ports.ExecutionRunObservation {
	return execution.ObserveExecutionRun(run, current)
}
