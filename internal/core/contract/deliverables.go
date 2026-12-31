package contract

import (
	"cmp"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func readChildDeliverables(raw object, child *ports.ChildDefinition, code ports.ErrorCode) error {
	if value, present := raw["deliverables"]; present {
		ids, valid := textList(value, 64, ValidToken, true)
		if !valid {
			return ErrorDetail(code, nil, "deliverables must contain unique deliverable IDs.")
		}
		slices.Sort(ids)
		child.Deliverables = ids
	}
	if value, present := raw["consumes"]; present {
		items, valid := value.([]any)
		if !valid || len(items) > 64 {
			return ErrorDetail(code, nil, "consumes must be an array of up to 64 child deliverable references.")
		}
		seen := make(map[ports.DeliverableConsumption]bool, len(items))
		for _, item := range items {
			entry, _ := item.(object)
			key, _ := entry["child_key"].(string)
			id, _ := entry["deliverable"].(string)
			ref := ports.DeliverableConsumption{ChildKey: key, Deliverable: id}
			if !hasFields(entry, []string{"child_key", "deliverable"}, nil) || !ValidToken(key) || !ValidToken(id) || seen[ref] {
				return ErrorDetail(code, nil, "consumes must contain unique child_key and deliverable pairs.")
			}
			seen[ref] = true
			child.Consumes = append(child.Consumes, ref)
		}
		slices.SortFunc(child.Consumes, func(a, b ports.DeliverableConsumption) int {
			return cmp.Or(cmp.Compare(a.ChildKey, b.ChildKey), cmp.Compare(a.Deliverable, b.Deliverable))
		})
	}
	return nil
}

// ordered follows depends_on, so each node's upstream set has already been built.
func validateDeliverableSources(ordered []ports.ChildDefinition, byName map[string]ports.ChildDefinition) error {
	upstream := make(map[string]map[string]bool, len(ordered))
	for _, child := range ordered {
		ancestors := make(map[string]bool, len(child.DependsOn))
		for _, dep := range child.DependsOn {
			ancestors[dep] = true
			maps.Copy(ancestors, upstream[dep])
		}
		upstream[child.Name] = ancestors
		for _, ref := range child.Consumes {
			if _, exists := byName[ref.ChildKey]; !exists {
				return ErrorDetail(invalidSpec, nil, "consumes references an unknown child_key.")
			}
			if !ancestors[ref.ChildKey] {
				return ErrorDetail(invalidSpec, nil, "consumes must reference a child upstream through depends_on.")
			}
		}
	}
	return nil
}

// ParentDependencyGraph projects a normalized parent as topologically ordered
// nodes and planned handoff rows. The rows describe the plan before execution.
func ParentDependencyGraph(parent ports.ParentDefinition) (ports.JSONDocument, error) {
	nodes := make([]object, 0, len(parent.Children))
	handoffs := []object{}
	deliverables := make(map[string][]string, len(parent.Children))
	for _, child := range parent.Children {
		deliverables[child.Name] = child.Deliverables
	}
	for _, child := range parent.Children {
		node := object{"child_key": child.Name, "depends_on": append([]string{}, child.DependsOn...),
			"deliverables": append([]string{}, child.Deliverables...)}
		// Compare normalized drafts without returning worker instructions.
		if ValidSHA(child.Spec.Digest) {
			node["spec_sha256"] = child.Spec.Digest
		}
		if child.Execution != nil {
			node["execution_node_id"] = *child.Execution
		}
		nodes = append(nodes, node)
		for _, planned := range ChildPlannedHandoffs(child, deliverables) {
			row := object{"provider_child_key": planned.Provider, "consumer_child_key": planned.Consumer, "relation": planned.Relation,
				"deliverable": planned.Deliverable, "available_when": planned.AvailableWhen, "status": planned.Status}
			if planned.Hint != "" {
				row["hint"] = planned.Hint
			}
			handoffs = append(handoffs, row)
		}
	}
	return Encode(object{"nodes": nodes, "handoffs": handoffs})
}

// ChildPlannedHandoffs describes the frozen plan using only visible producers.
// A present key with no declarations still represents a visible producer.
func ChildPlannedHandoffs(child ports.ChildDefinition, visible map[string][]string) []ports.PlannedHandoff {
	var handoffs []ports.PlannedHandoff
	passed := "provider_passed"
	declared := make(map[string]bool, len(child.Consumes))
	for _, ref := range child.Consumes {
		outputs, allowed := visible[ref.ChildKey]
		if !allowed {
			continue
		}
		declared[ref.ChildKey] = true
		row := ports.PlannedHandoff{Provider: ref.ChildKey, Consumer: child.Name, Deliverable: &ref.Deliverable, Relation: "ancestor"}
		if slices.Contains(child.DependsOn, ref.ChildKey) {
			row.Relation = "direct"
		}
		if slices.Contains(outputs, ref.Deliverable) {
			row.Status, row.AvailableWhen = "declared", &passed
		} else {
			row.Status = "unassigned"
			row.Hint = "Declare the required ID in the provider's deliverables or correct the consumes reference."
		}
		handoffs = append(handoffs, row)
	}
	for _, dep := range child.DependsOn {
		if _, allowed := visible[dep]; allowed && !declared[dep] {
			handoffs = append(handoffs, ports.PlannedHandoff{Provider: dep, Consumer: child.Name,
				Relation: "direct", Status: "coarse", AvailableWhen: &passed,
				Hint: "Declare a deliverable and consumes reference if this dependency waits for a specific interface or artifact."})
		}
	}
	return handoffs
}
