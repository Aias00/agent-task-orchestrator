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
	return RedactReviewDocument(raw, redact)
}

// RedactReviewDocument also handles parsed drafts replayed for format repair.
// An empty result means the entire document must be withheld.
func RedactReviewDocument(raw []byte, redact func(string) string) string {
	if redact == nil {
		return ""
	}
	// The legacy package embeds arrays as well as objects. Keep the same
	// duplicate-key and numeric checks without inventing a second decoder.
	wrapper := append([]byte(`{"":`), raw...)
	root, err := contract.ParseObject(append(wrapper, '}'), ports.ErrInvalidEvidence)
	if err != nil || len(root) != 1 {
		return ""
	}
	var clean func(any) (any, bool)
	clean = func(v any) (any, bool) {
		switch x := v.(type) {
		case string:
			return public(redact(x), nil, nil), true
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
				if public(redact(key), nil, nil) != key {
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
	value, ok := clean(root[""])
	if !ok {
		return ""
	}
	return wireJSON(value)
}
