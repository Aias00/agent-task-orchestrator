package task

import (
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ParentTarget resolves within an already authorized parent. Nil identifies
// the parent itself. The returned member is drawn from the frozen snapshot.
func ParentTarget(parent ports.ParentSnapshot, operation ports.Operation, address ports.TaskTarget, section string) (*ports.ChildSnapshot, error) {
	id := parent.Task.ID
	selected := address.ChildTaskID
	if address.TaskID != id {
		if selected != nil {
			return nil, contract.Error(ports.ErrUsage, &id)
		}
		selected = &address.TaskID
	}
	if (operation == ports.OpStop || operation == ports.OpCleanup) && selected != nil {
		return nil, contract.Error(ports.ErrParentTaskControl, &id)
	}
	if (operation == ports.OpAnswer || operation == ports.OpRecover) && selected == nil {
		return nil, contract.ErrorDetail(ports.ErrParentTaskControl, &id, "Select the task that owns the question.")
	}
	if selected == nil {
		switch operation {
		case ports.OpStatus, ports.OpResume, ports.OpInbox, ports.OpActionItems, ports.OpStop, ports.OpInputAdd, ports.OpInputList, ports.OpReceipts, ports.OpReceiptAck, ports.OpRecheck, ports.OpCleanup:
			return nil, nil
		case ports.OpEvidence:
			if oneOf(section, "", "manifest", "runtime", "usage", "incidents", "run_usage", "execution_timeline") {
				return nil, nil
			}
		}
		return &parent.Final, nil
	}
	if err := contract.RequireID(string(*selected), "task"); err != nil {
		return nil, err
	}
	if parent.Final.Task.ID == *selected {
		return &parent.Final, nil
	}
	for _, member := range parent.Children {
		if member.Task.ID == *selected {
			return &member, nil
		}
	}
	return nil, contract.Error(ports.ErrNotFound, nil)
}

func ParentInputBlocker(parent ports.ParentSnapshot, member *ports.ChildSnapshot) ports.ErrorCode {
	if parent.Status == "completed" || parent.Status == "notifying" {
		return ports.ErrInputTaskCompleted
	}
	if member == nil {
		return ""
	}
	if member.Artifact != nil || oneOf(member.State, "passed", "awaiting_acceptance", "invalidating", "invalidated") {
		return ports.ErrInputRebuildRequired
	}
	if member.Task.Kind == ports.FinalTask && parent.Definition.Spec.Reviewer == nil {
		for _, c := range parent.Definition.Spec.Contract.Acceptance {
			if c.Kind == ports.ManualCriterion {
				return ""
			}
		}
		return ports.ErrTaskControlUnsupported
	}
	return ""
}

func FinalDefinition(parent ports.ParentDefinition) ports.ChildDefinition {
	deps := make([]string, 0, len(parent.Children))
	for _, child := range parent.Children {
		deps = append(deps, child.Name)
	}
	return ports.ChildDefinition{Name: contract.FinalChild, DependsOn: deps, Execution: parent.FinalExecution, Spec: parent.Spec}
}
