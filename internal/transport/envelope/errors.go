package envelope

import (
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ExitCode returns the CLI exit code for an error code.
func ExitCode(code ports.ErrorCode) int {
	return contract.ExitCode(&ports.APIError{Code: code})
}

// HTTPStatus maps an envelope to an HTTP status line.
func HTTPStatus(r Result) int {
	if r.OK {
		return 200
	}
	if r.Error == nil {
		return 500
	}
	return contract.HTTPStatus(r.Error)
}

// DefaultMessage returns the stable public message for a code when none is supplied.
func DefaultMessage(code ports.ErrorCode) string {
	return contract.Error(code, nil).Message
}

// SafeCode bounds diagnostic reasons to the transport's recognized taxonomy.
func SafeCode(code ports.ErrorCode) ports.ErrorCode {
	return contract.SafeErrorCode(code)
}
