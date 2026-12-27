package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

// InboundKey keeps source-scoped delivery identity separate from the content
// fingerprint used to distinguish a replay from a conflicting redelivery.
func InboundKey(prefix string, identity ...string) (ports.RequestKey, error) {
	digest, err := Digest(identity)
	if err != nil {
		return "", err
	}
	return ports.RequestKey(prefix + string(digest)), nil
}
