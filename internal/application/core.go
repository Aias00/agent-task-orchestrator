package application

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// Core is the narrow composition facade for task lifecycle operations. It
// deliberately contains no project, notification, webhook, statistics, or
// publication state. Hosts may provide the underlying command and query
// services independently while transports consume one stable boundary.
type Core struct {
	ports.TaskCommands
	ports.TaskQueries
}

var _ ports.CoreService = Core{}
