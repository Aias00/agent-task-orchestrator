package validate

import (
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func actionItemsArguments(args map[string]any) error {
	for field, value := range args {
		switch field {
		case "repo", "node":
			s, ok := value.(string)
			if !ok || !utf8.ValidString(s) || !contract.ValidAlias(s) {
				return usage()
			}
		case "cursor":
			s, ok := value.(string)
			if !ok || !contract.ValidSHA(ports.SHA256(s)) {
				return usage()
			}
		case "parent_task_id":
			if _, err := requireTask(args, field); err != nil {
				return err
			}
		case "questions_only":
			if value != true && value != false && value != "true" && value != "false" {
				return usage()
			}
		case "limit":
			if _, err := requireIntRange(args, field, 1, 100); err != nil {
				return err
			}
		default:
			return usage()
		}
	}
	return nil
}
