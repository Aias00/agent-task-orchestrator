package record

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

type ClusterNodeConfig struct {
	Capacity     int               `json:"capacity"`
	Repositories []ports.RepoAlias `json:"repositories"`
	TokenSHA     ports.SHA256      `json:"token_sha256"`
}
