package mcpbridge

import (
	"encoding/json"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func actionItemsSchema(authority ports.Authority) *jsonschema.Schema {
	schema := &jsonschema.Schema{Type: "object"}
	ops, err := contract.Operations(authority == ports.ClusterAuthority, true)
	if err == nil {
		for _, op := range ops {
			if op.Operation == ports.OpActionItems {
				_ = json.Unmarshal(op.Schema, schema)
				break
			}
		}
	}
	return schema
}
