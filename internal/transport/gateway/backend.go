// Package gateway dispatches validated transport calls into internal/ports application APIs.
package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Backend is the injected application surface. Nil fields remain unimplemented until DI wires them.
type Backend struct {
	// OpenTasks pins a deployment session and its authorization snapshot for
	// one request. Workers and pre-enrollment installations have no session.
	OpenTasks func(context.Context, ports.Caller, ports.Operation, map[string]any) (Backend, func() error, error)
	// CheckTaskSession rechecks the pinned controller policy after the node
	// session has been released, including while finishing transport ingress.
	CheckTaskSession func(context.Context) error
	ResolveTaskLink  func(context.Context, string, ports.TaskID) (ports.TaskID, bool, error)
	ProjectCommands  ports.ProjectCommands
	ProjectQueries   ports.ProjectQueries
	Workbench        ports.ProjectWorkbenchService
	Resources        ports.ProjectResources
	Automation       ports.ProjectAutomationService
	Dispatch         ports.ProjectDispatchService
	Identity         ports.ProjectIdentityService
	Commands         ports.TaskCommands
	Queries          ports.TaskQueries
	Board            ports.ExecutionBoardService
	// DefaultNode is set only for a proven in-process execution binding.
	// A listener connected to a shared controller cannot infer one.
	DefaultNode      ports.NodeID
	Notification     ports.BoardNotificationService
	SubmissionOrigin func(context.Context, ports.TaskBinding) (ports.SubmissionOrigin, error)
	FailureMuted     func(context.Context, ports.TaskID) (bool, error)
	PreviewOrigin    func(context.Context, ports.Caller) (ports.SubmissionOrigin, error)
	OriginPolicy     func(context.Context, ports.Caller, ports.Repository, ports.SubmissionOrigin) ports.InterventionDelivery
	Health           ports.ServiceHealth
	Authorizer       ports.Authorizer
	Ingress          ports.IngressStore
	IngressAuthority ports.Authority // original transport authority for an enrolled listener
	Codec            ports.ContractCodec
	Projector        *presentation.Projector
	Pricing          ports.InsightPricing
	GitHub           ports.GitHubService
}

func (b Backend) coreCommands() ports.TaskCommands {
	return b.Commands
}

func (b Backend) coreQueries() ports.TaskQueries {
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
