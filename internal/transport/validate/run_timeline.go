package validate

import (
	"math"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func normalizeTimeline(op ports.Operation, args map[string]any) error {
	_, version := args["trace_version"]
	_, run := args["run_id"]
	_, event := args["event_id"]
	_, source := args["source_instance"]
	_, page := args["page_cursor"]
	_, cursor := args["cursor"]
	_, limit := args["limit"]
	if op == ports.OpEvidence && args["section"] == "run_usage" && run {
		if version || event || source || page || cursor {
			return usage()
		}
		_, err := requireRun(args, "run_id")
		return err
	}
	if op == ports.OpEvidence && args["section"] == "execution" && (run || source) {
		if !run || version || event || page || cursor || limit {
			return usage()
		}
		if _, err := requireRun(args, "run_id"); err != nil {
			return err
		}
		if source {
			_, err := requireSHA(args, "source_instance")
			return err
		}
		return nil
	}
	if !version && !run && !event && !page && !source && op == ports.OpEvidence && args["section"] != "trace" {
		return nil
	}
	if op == ports.OpEvidence && args["section"] != "trace" ||
		page && cursor || event && (cursor || limit || page) || source && !event {
		return usage()
	}
	for key := range args {
		switch key {
		case "task_id", "child_task_id", "section", "run_id", "source_instance", "page_cursor":
		case "trace_version":
			if _, err := requireIntRange(args, key, 1, 1); err != nil {
				return err
			}
		case "event_id":
			if _, err := requireIntRange(args, key, 1, math.MaxInt64); err != nil {
				return err
			}
		case "cursor":
			if err := requireJSONIntRange(args, key, 0, math.MaxInt64); err != nil {
				return err
			}
		case "limit":
			if err := requireJSONIntRange(args, key, 1, contract.TracePageLimit); err != nil {
				return err
			}
		default:
			return usage()
		}
	}
	if run {
		if _, err := requireRun(args, "run_id"); err != nil {
			return usage()
		}
	}
	if source {
		if _, err := requireSHA(args, "source_instance"); err != nil {
			return usage()
		}
	}
	if page {
		if token, err := requireText(args, "page_cursor"); err != nil || len(token) > ports.TimelineCursorMax {
			return usage()
		}
	}
	return nil
}

// TimelineQuery decodes the additive options after validation. Numeric-only
// requests keep their existing cursor and response format.
func TimelineQuery(args map[string]any) *ports.TimelineQuery {
	var q ports.TimelineQuery
	if v, ok := args["trace_version"].(int64); ok {
		n := int(v)
		q.Version = &n
	}
	if v, ok := args["run_id"].(string); ok {
		id := ports.RunID(v)
		q.RunID = &id
	}
	if v, ok := args["event_id"].(int64); ok {
		id := ports.EventID(v)
		q.EventID = &id
	}
	if v, ok := args["page_cursor"].(string); ok {
		q.PageCursor = &v
	}
	if v, ok := args["source_instance"].(string); ok {
		id := ports.InstanceID(v)
		q.SourceInstance = &id
	}
	if q == (ports.TimelineQuery{}) {
		return nil
	}
	return &q
}
