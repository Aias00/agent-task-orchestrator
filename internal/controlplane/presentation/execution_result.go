package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func publicExecutionResult(view ports.StatusView) *ports.ExecutionResult {
	return task.PublicExecutionResult(view)
}
