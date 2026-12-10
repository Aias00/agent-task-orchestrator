package task

import (
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func ReviewBudget(answer string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(answer, "+"))
	if err != nil || n < 1 || n > 50 || answer != "+"+strconv.Itoa(n) {
		return 0, contract.Error(ports.ErrUsage, nil)
	}
	return n, nil
}

func ValidateQuestion(req ports.AskRequest) error {
	if req.Kind == ports.ReviewBudgetQuestion || strings.TrimSpace(req.Question) == "" || len(req.Question) > 8192 || strings.ContainsRune(req.Question, 0) ||
		strings.TrimSpace(req.Kind) == "" || len(req.Kind) > 128 || len(req.Reason) > 8192 {
		return contract.Error(ports.ErrUsage, nil)
	}
	return nil
}
