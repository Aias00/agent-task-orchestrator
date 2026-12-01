package task

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func ValidateQuestion(req ports.AskRequest) error {
	if strings.TrimSpace(req.Question) == "" || len(req.Question) > 8192 || strings.ContainsRune(req.Question, 0) ||
		strings.TrimSpace(req.Kind) == "" || len(req.Kind) > 128 || len(req.Reason) > 8192 {
		return contract.Error(ports.ErrUsage, nil)
	}
	return nil
}
