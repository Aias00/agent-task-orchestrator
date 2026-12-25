// Package gateway dispatches validated transport calls into internal/ports application APIs.
package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

// Backend is the injected application surface. Nil fields remain unimplemented until DI wires them.
type Backend struct {
	Core             ports.CoreService
	ProjectCommands  ports.ProjectCommands
	ProjectQueries   ports.ProjectQueries
	Workbench        ports.ProjectWorkbenchService
	Resources        ports.ProjectResources
	Automation       ports.ProjectAutomationService
	Dispatch         ports.ProjectDispatchService
	Provisioning     ports.ProjectProvisioningService
	Identity         ports.ProjectIdentityService
	Commands         ports.TaskCommands
	Queries          ports.TaskQueries
	Board            ports.ExecutionBoardService
	Notification     ports.BoardNotificationService
	SubmissionOrigin func(context.Context, ports.TaskID) (ports.SubmissionOrigin, error)
	Health           ports.ServiceHealth
	Authorizer       ports.Authorizer
	Journal          ports.RequestJournal
	Ingress          ports.IngressStore
	Codec            ports.ContractCodec
	Projector        *presentation.Projector
	Pricing          ports.InsightPricing
	GitHub           ports.GitHubService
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
	return b.Board
}

func (b Backend) notificationService() ports.BoardNotificationService {
	return b.Notification
}

// WorkbenchConfigured reports whether request-facing collaboration capabilities
// are wired. Resource-only hosts remain resource-only in transport discovery.
func (b Backend) WorkbenchConfigured() bool {
	return b.ProjectCommands != nil || b.ProjectQueries != nil || b.Workbench != nil || b.Automation != nil
}

// Gateway serves every CLI/REST/MCP/node entry through one authorization and envelope path.
type Gateway struct {
	Backend Backend
}
