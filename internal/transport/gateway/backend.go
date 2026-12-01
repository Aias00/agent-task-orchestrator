// Package gateway dispatches validated transport calls into internal/ports application APIs.
package gateway

import (
	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

// Backend is the injected application surface. Nil fields remain unimplemented until DI wires them.
type Backend struct {
	Projects   *application.Projects
	Commands   ports.TaskCommands
	Resources  ports.ProjectResources
	Queries    ports.TaskQueries
	Health     ports.ServiceHealth
	Authorizer ports.Authorizer
	Journal    ports.RequestJournal
	Codec      ports.ContractCodec
	Projector  *presentation.Projector
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
	Pricing    ports.InsightPricing
=======
	Projects   *application.Projects
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
}

// Gateway serves every CLI/REST/MCP/node entry through one authorization and envelope path.
type Gateway struct {
	Backend Backend
}
