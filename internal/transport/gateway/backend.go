// Package gateway dispatches validated transport calls into internal/ports application APIs.
package gateway

import (
	"context"
	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

// Backend is the injected application surface. Nil fields remain unimplemented until DI wires them.
type Backend struct {
	Core           ports.CoreService
	Projects       *application.Projects
	ProjectService ports.ProjectControlPlane
	Automation     bool
	Commands       ports.TaskCommands
	Resources      ports.ProjectResources
	Queries        ports.TaskQueries
	// ExecutionBoard and Notifications remain compatibility fields for host
	// composition. Gateway handlers consume the interface fields below.
	ExecutionBoard   application.ExecutionBoard
	Board            ports.ExecutionBoardService
	Notifications    application.BoardNotifications
	Notification     ports.BoardNotificationService
	SubmissionOrigin func(context.Context, ports.TaskID) (ports.SubmissionOrigin, error)
	Health           ports.ServiceHealth
	Authorizer       ports.Authorizer
	Journal          ports.RequestJournal
	Ingress          ports.IngressStore
	Codec            ports.ContractCodec
	Projector        *presentation.Projector
	Pricing          ports.InsightPricing
}

func (b Backend) coreCommands() ports.TaskCommands {
	if b.Core != nil {
		return b.Core
	}
	return b.Commands
}

func (b Backend) coreQueries() ports.TaskQueries {
	if b.Core != nil {
		return b.Core
	}
	return b.Queries
}

func (b Backend) executionBoardService() ports.ExecutionBoardService {
	if b.Board != nil {
		return b.Board
	}
	return b.ExecutionBoard
}

func (b Backend) notificationService() ports.BoardNotificationService {
	if b.Notification != nil {
		return b.Notification
	}
	return b.Notifications
}

func (b Backend) projectService() ports.ProjectControlPlane {
	if b.ProjectService != nil {
		return b.ProjectService
	}
	return b.Projects
}

// Gateway serves every CLI/REST/MCP/node entry through one authorization and envelope path.
type Gateway struct {
	Backend Backend
}
