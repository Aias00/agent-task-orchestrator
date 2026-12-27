package validate

import "github.com/Aias00/agent-task-orchestrator/internal/core/ports"

func WorkerVersionRequest(args map[string]any) ports.WorkerVersionRequest {
	provider, _ := args["provider"].(string)
	version, _ := args["version"].(string)
	key, _ := args["request_id"].(string)
	confirm, _ := args["confirm"].(bool)
	return ports.WorkerVersionRequest{Provider: ports.ProviderKind(provider), Version: version, Key: ports.RequestKey(key), Confirm: confirm}
}
