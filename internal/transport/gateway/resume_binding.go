package gateway

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func parseResumeBinding(value any) (ports.ResumeBinding, error) {
	var out ports.ResumeBinding
	raw, err := json.Marshal(value)
	if err != nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	// Struct decoding also matches folded field names, so check the keys first.
	for key, field := range fields {
		switch key {
		case "run_id", "generation", "control_epoch":
		case "only_if_blocked":
			if flag := string(field); flag != "true" && flag != "false" {
				return out, contract.Error(ports.ErrUsage, nil)
			}
		default:
			return out, contract.Error(ports.ErrUsage, nil)
		}
	}
	for _, key := range []string{"run_id", "generation", "control_epoch"} {
		if _, ok := fields[key]; !ok {
			return out, contract.Error(ports.ErrUsage, nil)
		}
	}
	if json.Unmarshal(raw, &out) != nil || out.Run != nil && !contract.ValidID(string(*out.Run), "run") ||
		out.Generation != nil && *out.Generation < 0 || out.Epoch != nil && *out.Epoch < 0 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	return out, nil
}
