package mcpbridge

import (
	"encoding/json"
	"errors"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func actionItemsSchema(authority ports.Authority) (*jsonschema.Schema, error) {
	ops, err := describeOperations(authority == ports.ClusterAuthority, true)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		if op.Operation == ports.OpActionItems {
			var schema jsonschema.Schema
			if err := json.Unmarshal(op.Schema, &schema); err != nil {
				return nil, err
			}
			return &schema, nil
		}
	}
	return nil, errors.New("action items schema missing")
}
