// Package gateway dispatches validated transport calls into internal/ports application APIs.
package gateway

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

// Backend is the injected application surface. Nil fields remain unimplemented until DI wires them.
type Backend struct {
	Commands   ports.TaskCommands
	Resources  ports.ProjectResources
	Queries    ports.TaskQueries
	Health     ports.ServiceHealth
	Authorizer ports.Authorizer
	Journal    ports.RequestJournal
	Codec      ports.ContractCodec
	Projector  *presentation.Projector
}

// Gateway serves every CLI/REST/MCP/node entry through one authorization and envelope path.
type Gateway struct {
	Backend Backend
}
