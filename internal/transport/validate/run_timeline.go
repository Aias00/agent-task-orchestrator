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
		optionalIntRange(args, "cursor", 0, math.MaxInt64)
		optionalIntRange(args, "limit", 1, contract.TracePageLimit)
		return nil
	}
	if op == ports.OpEvidence && args["section"] != "trace" ||
		page && cursor || event && (cursor || limit || page) || source && !event {
		return usage()
	}
	for key, bounds := range map[string][2]int64{
		"trace_version": {1, 1}, "event_id": {1, math.MaxInt64},
		"cursor": {0, math.MaxInt64}, "limit": {1, contract.TracePageLimit},
	} {
		if _, exists := args[key]; exists {
			if _, err := requireIntRange(args, key, bounds[0], bounds[1]); err != nil {
				return err
			}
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
