package http

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBoardTaskOperationClassifiesGitHubOperations(t *testing.T) {
	for _, op := range []ports.Operation{ports.OpGithubBoard, ports.OpGithubPREvidence} {
		if !boardTaskOperation(op, false) || !boardTaskOperation(op, true) {
			t.Errorf("%s must be a board read operation", op)
		}
	}
	for _, op := range []ports.Operation{ports.OpGithubPRRefresh, ports.OpGithubSync, ports.OpGithubRepoAdd, ports.OpGithubRepoUpdate, ports.OpGithubRepoRemove} {
		if boardTaskOperation(op, false) {
			t.Errorf("%s must require execution board actions", op)
		}
		if !boardTaskOperation(op, true) {
			t.Errorf("%s must be classified as an execution board action", op)
		}
	}
}
