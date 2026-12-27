package envelope

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Transport unit tests are delivered but not executed by worker policy.
func TestHTTPStatusMapping(t *testing.T) {
	if got := HTTPStatus(Fail(ports.ErrAuthRequired, "", nil)); got != 401 {
		t.Fatalf("auth=%d", got)
	}
	if got := HTTPStatus(Fail(ports.ErrRequestConflict, "", nil)); got != 409 {
		t.Fatalf("conflict=%d", got)
	}
}

func TestExitCodes(t *testing.T) {
	if ExitCode(ports.ErrUsage) != 2 {
		t.Fatalf("usage exit")
	}
	if ExitCode(ports.ErrForbidden) != 3 {
		t.Fatalf("forbidden exit")
	}
}
