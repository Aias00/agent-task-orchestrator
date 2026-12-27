// Package feishusession defines durable Feishu topic and summary records.
package feishusession

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ID(key string) string {
	return "conv-" + strings.TrimPrefix(key, "webhook-v1:")
}

func ValidID(id string) bool {
	digest, ok := strings.CutPrefix(id, "conv-")
	return ok && contract.ValidSHA(ports.SHA256(digest))
}
