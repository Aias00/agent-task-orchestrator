package catalog

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ExecutionBoardSchema describes the native selectors and, for historical
// registries only, the optional authority selector.
func ExecutionBoardSchema(registry bool) json.RawMessage {
	props := map[string]any{}
	for _, key := range []string{"node", "project_id", "display_phase", "responsible", "search", "sort", "cursor", "root_task_id", "member_cursor"} {
		props[key] = map[string]any{"type": "string"}
	}
	for _, key := range []string{"assigned_to_me", "standalone_only"} {
		props[key] = map[string]any{"type": "boolean"}
	}
	for _, key := range []string{"limit", "member_limit"} {
		props[key] = map[string]any{"type": "integer", "minimum": 1}
	}
	if registry {
		props["source"] = map[string]any{"type": "string", "description": "Select one configured task authority or all. Omit for native reads."}
		props["root_task_id"] = map[string]any{"type": "string", "description": "Native task ID or source:task-id."}
	}
	raw, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "additionalProperties": false})
	return raw
}

// SourceSchema adds selectors only for enrolled callers. Native schemas
// continue to validate the arguments after the source has been resolved.
func SourceSchema(op ports.Operation, raw json.RawMessage) json.RawMessage {
	if !SourceRead(op) && !SourceControl(op) && op != ports.OpNodes {
		return raw
	}
	if op == ports.OpExecutionBoard {
		return ExecutionBoardSchema(true)
	}
	type object = map[string]any
	var schema object
	if json.Unmarshal(raw, &schema) != nil {
		return raw
	}
	props, ok := schema["properties"].(object)
	if !ok {
		return raw
	}
	description := "Select one configured task authority or all. Omit for native reads."
	if SourceControl(op) {
		description = "Select one configured authority. Task controls also accept a qualified task ID."
	}
	props["source"] = object{"type": "string", "description": description}
	if op == ports.OpSubmit || op == ports.OpValidate {
		props["node"] = object{"type": "string", "description": "Select one remote node using source:node, or select source and specify all execution, integration and final nodes in the workflow."}
		// Native requests retain their original spec variants. The remote
		// authority validates the spec after the selected node is applied.
		if native, ok := schema["oneOf"].([]any); ok {
			placed := object{
				"required":   []string{"source", "repo", "spec"},
				"properties": object{"spec": object{"type": "object", "required": []string{"children", "integration_node_id", "final_node_id"}}},
			}
			single := object{"required": []string{"node", "repo"}}
			for i, entry := range native {
				native[i] = object{"allOf": []any{entry, object{"not": object{"anyOf": []any{single, placed}}}}}
			}
			props["spec"] = object{"type": "object"}
			schema["oneOf"] = append(native, single, object{"allOf": []any{placed, object{"not": object{"required": []string{"node"}}}}})
		}
	}
	if op == ports.OpStatus {
		props["command_cursor"] = object{"type": "integer", "minimum": 0, "maximum": int64(1<<63 - 1)}
		props["command_limit"] = object{"type": "integer", "minimum": 1, "maximum": 100}
	}
	if op == ports.OpList || op == ports.OpActionItems {
		props["node"] = object{"type": "string"}
	}
	if op == ports.OpList {
		props["cursor"] = object{"type": "string", "minLength": 1}
	}
	for _, key := range []string{"task_id", "child_task_id", "parent_task_id", "root_task_id"} {
		if props[key] != nil {
			props[key] = object{"type": "string", "description": "Native task ID or source:task-id."}
		}
	}
	out, _ := json.Marshal(schema)
	return out
}
