package record

import (
	"fmt"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// BoundWorktree converts the recorded ref for Git operations. A readmitted
// member keeps its task ID for frozen policy lookup and gets its own checkout.
func BoundWorktree(binding ports.TaskBinding, wt ports.Worktree) ports.Worktree {
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	if binding.ParentID != nil && binding.Generation != nil && *binding.Generation > 0 {
		id := StableTaskID(*binding.ParentID, fmt.Sprintf("execution/%s/%d", binding.ChildName, *binding.Generation))
		wt.Task.LocalTaskID = &id
	}
	return wt
}
