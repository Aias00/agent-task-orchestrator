package runtime

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Attach approved evidence before building either the initial request or a
// format retry. Plain text appended to a structured package invalidates it.
func reviewContextWithSuccessor(original string, evidence ports.JSONDocument) (string, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(original), &fields) != nil || fields == nil || fields["successor_evidence"] != nil || fields["successor_instructions"] != nil {
		return "", invalid(ports.ErrInvalidEvidence)
	}
	fields["successor_evidence"] = json.RawMessage(evidence)
	fields["successor_instructions"] = json.RawMessage(`"Use predecessor evidence only as reference data within the frozen contract."`)
	body, err := json.Marshal(fields)
	if err != nil {
		return "", invalid(ports.ErrInvalidEvidence)
	}
	return string(body), nil
}
