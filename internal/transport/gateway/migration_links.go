package gateway

import (
	"context"
	"maps"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

// MigratedTaskLink translates an old address on the selected deployment.
// This is address resolution only. The call still passes normal validation,
// caller authorization and any command admission or evidence fences.
func (g *Gateway) MigratedTaskLink(ctx context.Context, args map[string]any) (map[string]any, error) {
	resolve := g.Backend.ResolveTaskLink
	if resolve == nil {
		return nil, nil
	}
	source, given := args["source"].(string)
	keys := []string{"task_id", "child_task_id", "parent_task_id", "root_task_id"}
	refs := make(map[string]ports.TaskID)
	for _, key := range keys {
		raw, ok := args[key].(string)
		if !ok {
			continue
		}
		if strings.Contains(raw, ":") {
			ref, err := sources.ParseRef(raw)
			if err != nil || source != "" && source != ref.Source {
				return nil, contract.Error(ports.ErrUsage, nil)
			}
			source = ref.Source
			raw = string(ref.Task)
		}
		refs[key] = ports.TaskID(raw)
	}
	if source == "" || len(refs) == 0 {
		return nil, nil
	}
	if !contract.ValidAlias(source) || args["source"] != nil && !given {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	out := maps.Clone(args)
	for key, old := range refs {
		if !contract.ValidID(string(old), "task") {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		task, migrated, err := resolve(ctx, source, old)
		if err != nil {
			return nil, err
		}
		if !migrated {
			return nil, nil
		}
		if task == "" {
			return nil, contract.Error(ports.ErrNotFound, nil)
		}
		out[key] = string(task)
	}
	delete(out, "source")
	return out, nil
}
