package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func publicExecutionResult(view ports.StatusView) *ports.ExecutionResult {
	return task.PublicExecutionResult(view)
}
