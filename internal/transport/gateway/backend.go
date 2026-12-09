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
	Projects         *application.Projects
	Automation       bool
	Commands         ports.TaskCommands
	Resources        ports.ProjectResources
	Queries          ports.TaskQueries
	ExecutionBoard   application.ExecutionBoard
	Notifications    application.BoardNotifications
	SubmissionOrigin func(context.Context, ports.TaskID) (ports.SubmissionOrigin, error)
	Health           ports.ServiceHealth
	Authorizer       ports.Authorizer
	Journal          ports.RequestJournal
	Ingress          ports.IngressStore
	Codec            ports.ContractCodec
	Projector        *presentation.Projector
	Pricing          ports.InsightPricing
}

// Gateway serves every CLI/REST/MCP/node entry through one authorization and envelope path.
type Gateway struct {
	Backend Backend
}
