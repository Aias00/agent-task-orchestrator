package parent

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// PendingMemberAcceptance binds the available decision to the member snapshot.
func PendingMemberAcceptance(view ports.StatusView) *ports.PendingAcceptance {
	m := view.SurfaceMember
	if view.SurfaceStopped || m == nil || m.Task.ID != view.Task.Task.ID || m.Approval != nil ||
		(m.State != "awaiting_acceptance" && m.State != "passed") {
		return nil
	}
	binding := task.MemberAcceptance(*m)
	if binding == nil || !contract.ValidProduct(binding.ProductID) || !contract.ValidID(string(binding.RunID), "run") ||
		!contract.ValidSHA(binding.InputSHA256) {
		return nil
	}
	if m.State == "passed" {
		checkpoint := record.Get[record.Object](record.Object{"member": m.Document}, "member")
		if len(record.Get[[]string](checkpoint, "manual_criteria")) == 0 {
			return nil
		}
	}
	occurrence := task.MemberDecision(m.Task.ID, *binding)
	if _, recorded := ReadMemberDecision(*m, occurrence.ID); recorded {
		return nil
	}
	return &ports.PendingAcceptance{Product: binding.ProductID, Run: binding.RunID,
		Generation: binding.Generation, Input: binding.InputSHA256, Occurrence: occurrence.ID}
}
