package task

import (
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ConflictRepairAuthorization binds the repair to the parent and child's
// shared frozen authorization and workspace-write sandbox.
func ConflictRepairAuthorization(parent, child ports.WorkerContract) ports.SHA256 {
	if strings.TrimSpace(parent.Authorization) == "" || parent.Authorization != child.Authorization ||
		parent.Sandbox.Mode != ports.SandboxWorkspaceWrite || child.Sandbox.Mode != ports.SandboxWorkspaceWrite ||
		len(parent.Sandbox.WritableRoots) != 0 || len(child.Sandbox.WritableRoots) != 0 {
		return ""
	}
	raw, err := contract.Encode([]string{parent.Authorization, parent.Scope, child.Scope})
	if err != nil {
		return ""
	}
	return contract.SHA256(raw)
}
