package gateway

import (
	"bytes"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func parseResumeBinding(value any) (ports.ResumeBinding, error) {
	var out ports.ResumeBinding
	raw, err := json.Marshal(value)
	if err != nil {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 3 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	for _, key := range []string{"run_id", "generation", "control_epoch"} {
		if _, ok := fields[key]; !ok {
			return out, contract.Error(ports.ErrUsage, nil)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&out) != nil || out.Run != nil && !contract.ValidID(string(*out.Run), "run") ||
		out.Generation != nil && *out.Generation < 0 || out.Epoch != nil && *out.Epoch < 0 {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	return out, nil
}
