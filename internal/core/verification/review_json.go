package verification

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

// Redact decoded strings, never JSON syntax. In particular a quoted path in
// a shell command ends just before the quote, not after its escape byte.
// Keep number tokens exact and reject keys that would need to be renamed.
func reviewJSON(value any, redact func(string) string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	root, err := contract.ParseObject(raw, ports.ErrInvalidEvidence)
	if err != nil {
		return ""
	}
	var clean func(any) (any, bool)
	clean = func(v any) (any, bool) {
		switch x := v.(type) {
		case string:
			return redact(x), true
		case []any:
			for i, child := range x {
				next, ok := clean(child)
				if !ok {
					return nil, false
				}
				x[i] = next
			}
		case map[string]any:
			for key, child := range x {
				if redact(key) != key {
					return nil, false
				}
				// Preserve assignment redaction for credential-bearing JSON keys.
				if probe := key + "=value"; credential.RedactAssignments(probe) != probe {
					x[key] = "[redacted]"
					continue
				}
				next, ok := clean(child)
				if !ok {
					return nil, false
				}
				x[key] = next
			}
		}
		return v, true
	}
	if _, ok := clean(root); !ok {
		return ""
	}
	return wireJSON(root)
}
