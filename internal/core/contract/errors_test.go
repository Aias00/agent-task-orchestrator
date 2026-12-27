package contract

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func ErrorCodesForTest() []ports.ErrorCode {
	codes := make([]ports.ErrorCode, 0, len(errorDescriptions))
	for code := range errorDescriptions {
		codes = append(codes, code)
	}
	return codes
}
