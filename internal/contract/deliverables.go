package contract

import (
	"cmp"
	"maps"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
		if child.Execution != nil {
			node["execution_node_id"] = *child.Execution
		}
		nodes = append(nodes, node)
		declared := make(map[string]bool, len(child.Consumes))
		for _, ref := range child.Consumes {
			declared[ref.ChildKey] = true
			row := object{"provider_child_key": ref.ChildKey, "consumer_child_key": child.Name, "deliverable": ref.Deliverable}
			if slices.Contains(deliverables[ref.ChildKey], ref.Deliverable) {
				row["status"], row["available_when"] = "declared", "provider_passed"
			} else {
				row["status"], row["available_when"] = "unassigned", nil
				row["hint"] = "Declare the required ID in the provider's deliverables or correct the consumes reference."
			}
			handoffs = append(handoffs, row)
		}
		for _, dep := range child.DependsOn {
			if !declared[dep] {
				handoffs = append(handoffs, object{"provider_child_key": dep, "consumer_child_key": child.Name,
					"deliverable": nil, "status": "coarse", "available_when": "provider_passed",
					"hint": "Declare a deliverable and consumes reference if this dependency waits for a specific interface or artifact."})
			}
		}
	}
	return Encode(object{"nodes": nodes, "handoffs": handoffs})
}
