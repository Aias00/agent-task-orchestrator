package mcpbridge

import (
	"encoding/json"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func setEvidenceSchema(tool *mcpsdk.Tool, authority ports.Authority, op ports.Operation) {
	operations, err := contract.Operations(authority == ports.ClusterAuthority, true)
	if err == nil {
		for _, entry := range operations {
			if entry.Operation == op {
				tool.InputSchema = json.RawMessage(entry.Schema)
				break
			}
		}
	}
}
