package contract

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	FeishuResultKeyPrefix = "feishu-chat-v1:"
	FeishuTaskOrigin      = "feishu"
)

func ValidFeishuResultKey(key string) bool {
	digest, ok := strings.CutPrefix(key, FeishuResultKeyPrefix)
	return ok && ValidSHA(ports.SHA256(digest))
}

func FeishuResultBinding(principal ports.PrincipalID, key string) string {
	if principal == "" || !ValidFeishuResultKey(key) {
		return ""
	}
	digest, _ := Digest([]string{"feishu-result-binding-v1", string(principal), key})
	return string(digest)
}
