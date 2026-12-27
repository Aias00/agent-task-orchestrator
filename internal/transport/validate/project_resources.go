package validate

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func resourceArguments(op ports.Operation, args map[string]any) (map[string]any, error) {
	project, err := requireText(args, "project_id")
	if err != nil || !contract.ValidID(project, "project") {
		return nil, usage()
	}
	allowed := []string{"project_id"}
	requireID := func(field, kind string) bool {
		allowed = append(allowed, field)
		s, _ := args[field].(string)
		return contract.ValidID(s, kind)
	}
	optional := func(field string) bool {
		allowed = append(allowed, field)
		_, ok := args[field].(string)
		return args[field] == nil || ok
	}
	require := func(field string, valid func(string) bool) bool {
		allowed = append(allowed, field)
		s, _ := args[field].(string)
		return valid(s)
	}
	switch op {
	case ports.OpProjectResourceNodes:
		if !require("repo", contract.ValidAlias) {
			return nil, usage()
		}
	case ports.OpProjectResourceList:
		allowed = append(allowed, "limit")
		if _, ok := args["limit"]; ok {
			if _, err := requireIntRange(args, "limit", 1, 200); err != nil {
				return nil, err
			}
		}
		if !optional("cursor") {
			return nil, usage()
		}
	case ports.OpProjectResourceCapture:
		if !require("repo", contract.ValidAlias) || !require("request_id", contract.ValidRequestKey) || !optional("preview") {
			return nil, usage()
		}
		allowed = append(allowed, "paths", "nodes")
		for _, field := range []string{"paths", "nodes"} {
			if args[field] == nil && field == "paths" {
				continue
			}
			values, ok := args[field].([]any)
			if !ok {
				return nil, usage()
			}
			out := make([]string, 0, len(values))
			for _, v := range values {
				text, ok := v.(string)
				if !ok {
					return nil, usage()
				}
				out = append(out, text)
			}
			args[field] = out
		}
	case ports.OpProjectResourceRevoke:
		if !requireID("resource_id", "resource") || !require("request_id", contract.ValidRequestKey) {
			return nil, usage()
		}
	default:
		if !requireID("resource_id", "resource") || !requireID("task_id", "task") || !require("node", contract.ValidToken) {
			return nil, usage()
		}
		if _, supplied := args["child_task_id"]; supplied && !requireID("child_task_id", "task") {
			return nil, usage()
		}
		if op == ports.OpProjectResourceContent && !optional("path") {
			return nil, usage()
		}
		if op == ports.OpProjectResourceAction {
			validAction := func(s string) bool {
				return slices.Contains([]ports.ResourceAction{ports.ResourcePrepare, ports.ResourceStart, ports.ResourceStop, ports.ResourceCleanup}, ports.ResourceAction(s))
			}
			if !require("action", validAction) || !require("request_id", contract.ValidRequestKey) {
				return nil, usage()
			}
		}
	}
	for key := range args {
		if !slices.Contains(allowed, key) {
			return nil, usage()
		}
	}
	return args, nil
}
