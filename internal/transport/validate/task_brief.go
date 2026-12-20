package validate

import (
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func taskReadArguments(op ports.Operation, args map[string]any, cluster bool) error {
	if cluster {
		return contract.Error(ports.ErrNotFound, nil)
	}
	if op == ports.OpTaskEvent {
		taskErr := requireID(args, "task_id", "task")
		event, eventErr := requireText(args, "event_id")
		if taskErr != nil || eventErr != nil || len(args) != 2 || len(event) > 64 {
			return usage()
		}
		return nil
	}
	if op == ports.OpTaskChanges {
		taskErr := requireID(args, "task_id", "task")
		since, sinceErr := requireText(args, "since")
		if taskErr != nil || sinceErr != nil || len(since) > 64 {
			return usage()
		}
	}
	for key := range args {
		switch {
		case key == "limit":
			maximum := ports.TaskBriefMaxRows
			if op == ports.OpTaskChanges {
				maximum = ports.TaskChangesMaxRows
			}
			if _, err := requireIntRange(args, key, 1, int64(maximum)); err != nil {
				return err
			}
		case op == ports.OpTaskChanges && (key == "task_id" || key == "since"):
		case op == ports.OpTaskBrief && key == "repo":
			repo, err := requireText(args, key)
			if err != nil || !contract.ValidAlias(repo) {
				return usage()
			}
		case op == ports.OpTaskBrief && key == "expand":
			if _, ok := args[key].(bool); !ok {
				return usage()
			}
		default:
			return usage()
		}
	}
	return nil
}
