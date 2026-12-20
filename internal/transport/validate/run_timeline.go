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
	if value, present := args["event_kinds"]; present {
		if op == ports.OpEvidence && args["section"] != "trace" {
			return usage()
		}
		kinds, err := timelineEventKinds(value)
		if err != nil {
			return err
		}
		if event && len(kinds) != 0 {
			return usage()
		}
		if len(kinds) == 0 {
			delete(args, "event_kinds")
		} else {
			args["event_kinds"] = kinds
		}
	}
	if op == ports.OpEvidence && args["section"] == string(ports.EvidenceDelivery) {
		for k := range args {
			if k != "section" && k != "task_id" && k != "run_id" {
				return usage()
			}
		}
		if run {
			err := requireID(args, "run_id", "run")
			return err
		}
		return nil
	}
	if op == ports.OpEvidence && args["section"] == "run_usage" && run {
		if version || event || source || page || cursor {
			return usage()
		}
		err := requireID(args, "run_id", "run")
		return err
	}
	if op == ports.OpEvidence && args["section"] == "execution" && (run || source) {
		if !run || version || event || page || cursor || limit {
			return usage()
		}
		if err := requireID(args, "run_id", "run"); err != nil {
			return err
		}
		if source {
			err := requireString(args, "source_instance", validSHA)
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
		case "task_id", "child_task_id", "section", "run_id", "source_instance", "page_cursor", "event_kinds":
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
		if err := requireID(args, "run_id", "run"); err != nil {
			return usage()
		}
	}
	if source {
		if err := requireString(args, "source_instance", validSHA); err != nil {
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

func timelineEventKinds(value any) ([]string, error) {
	switch v := value.(type) {
	case []string:
		return contract.NormalizeEventKinds(v)
	case []any:
		if len(v) > contract.MaxTimelineEventKinds {
			return nil, usage()
		}
		kinds := make([]string, len(v))
		for i, item := range v {
			kind, ok := item.(string)
			if !ok {
				return nil, usage()
			}
			kinds[i] = kind
		}
		return contract.NormalizeEventKinds(kinds)
	default:
		return nil, usage()
	}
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
	q.EventKinds, _ = args["event_kinds"].([]string)
	if q.IsZero() {
		return nil
	}
	return &q
}
