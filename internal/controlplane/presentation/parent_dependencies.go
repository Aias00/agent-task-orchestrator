package presentation

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

const waitingParentRegistration = "waiting_parent_checkpoint_registration"

type DependencyEdge struct {
	TaskID       ports.TaskID     `json:"task_id,omitempty"`
	ChildKey     string           `json:"child_key"`
	Status       string           `json:"status"`
	Satisfied    bool             `json:"satisfied"`
	Gap          string           `json:"gap,omitempty"`
	Deliverables []string         `json:"deliverables,omitempty"`
	RunID        *ports.RunID     `json:"run_id,omitempty"`
	ProductID    *ports.ProductID `json:"product_id,omitempty"`
}

type MemberDependencies struct {
	DependsOn  []DependencyEdge `json:"depends_on,omitempty"`
	DependedBy []DependencyEdge `json:"depended_by,omitempty"`
}

// ParentDependencyIndex is keyed by authorized task ID. An empty entry
// represents a known member without edges.
type ParentDependencyIndex map[ports.TaskID]MemberDependencies

func parentDependencyIndex(parent ports.ParentSnapshot) ParentDependencyIndex {
	index := make(ParentDependencyIndex, len(parent.Children))
	members := make(map[string]ports.ChildSnapshot, len(parent.Children))
	for _, child := range parent.Children {
		if child.Task.ID == "" || child.Task.Kind == ports.FinalTask || child.Task.ID == parent.Final.Task.ID {
			continue
		}
		members[child.Task.ChildName] = child
		index[child.Task.ID] = MemberDependencies{}
	}
	for _, definition := range parent.Definition.Children {
		consumer, visible := members[definition.Name]
		if !visible {
			continue
		}
		deliverables := make(map[string][]string)
		for _, input := range definition.Consumes {
			deliverables[input.ChildKey] = append(deliverables[input.ChildKey], input.Deliverable)
		}
		unknown := false
		for _, key := range definition.DependsOn {
			provider, visible := members[key]
			if !visible && unknown {
				continue
			}
			unknown = unknown || !visible
			edge := DependencyEdge{Status: "unknown", Gap: "upstream_unknown"}
			if visible {
				edge = dependencyPeer(provider)
				edge.Deliverables = deliverables[key]
				switch {
				case inputGap(provider):
					edge.Gap = "input_pending"
				case provider.State == "passed":
					edge.Satisfied = true
				case edge.ProductID == nil && waitingForRegistration(provider):
					edge.Gap = waitingParentRegistration
				case edge.Status == "unknown":
					edge.Gap = "upstream_unknown"
				default:
					edge.Gap = "upstream_not_passed"
				}
				reverse := dependencyPeer(consumer)
				// Satisfaction and gap describe the same dependency in both
				// directions. The identity and bindings describe the peer.
				reverse.Satisfied, reverse.Gap, reverse.Deliverables = edge.Satisfied, edge.Gap, edge.Deliverables
				entry := index[provider.Task.ID]
				entry.DependedBy = append(entry.DependedBy, reverse)
				index[provider.Task.ID] = entry
			}
			entry := index[consumer.Task.ID]
			entry.DependsOn = append(entry.DependsOn, edge)
			index[consumer.Task.ID] = entry
		}
	}
	return index
}

func dependencyPeer(child ports.ChildSnapshot) DependencyEdge {
	edge := DependencyEdge{
		TaskID: child.Task.ID, ChildKey: child.Task.ChildName,
		Status: coalesce(child.State, "unknown"), RunID: child.RunID,
	}
	if product := checkpointProduct(child); product != nil {
		edge.ProductID = &product.ProductID
	}
	return edge
}

func checkpointProduct(child ports.ChildSnapshot) *ports.DependencyProduct {
	product := child.Artifact
	if product == nil || product.ProductID == "" || child.RunID == nil ||
		product.TaskID != child.Task.ID || product.Generation != child.Generation || product.RunID != *child.RunID {
		return nil
	}
	return product
}

func waitingForRegistration(child ports.ChildSnapshot) bool {
	return child.RunID != nil && !inputGap(child) &&
		(child.State == "running" || child.State == "completed" || child.State == "settled") &&
		(child.State == "completed" || child.State == "settled" || stringField(child.Document, "run_outcome") == "completed")
}

func inputGap(child ports.ChildSnapshot) bool {
	// Before settlement the selected revision can be under review while
	// formal coverage is still absent. Only the checkpoint can settle it.
	if stringField(child.Document, "error") == string(ports.ErrInputPending) {
		return true
	}
	if child.State == "passed" {
		return child.Input.Pending || child.Input.Stored > 0 &&
			(child.Input.Covered == nil || *child.Input.Covered < child.Input.Stored)
	}
	settled := child.State == "completed" || child.State == "settled" || stringField(child.Document, "run_outcome") == "completed"
	return settled && child.Input.Covered != nil && *child.Input.Covered < child.Input.Stored
}
