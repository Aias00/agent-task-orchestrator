package contract

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// ValidateTimeline is also called on the authenticated node path, where
// typed RPC requests bypass the public transport argument parser.
func ValidateTimeline(q *ports.TimelineQuery, cursor *ports.EventID, limit *int) error {
	if q == nil {
		return nil
	}
	if q.Version != nil && *q.Version != ports.TimelineVersion ||
		q.RunID != nil && !ValidID(string(*q.RunID), "run") ||
		cursor != nil && *cursor < 0 ||
		limit != nil && (*limit < 1 || *limit > TracePageLimit) ||
		q.PageCursor != nil && (cursor != nil || len(*q.PageCursor) == 0 || len(*q.PageCursor) > ports.TimelineCursorMax) ||
		q.EventID != nil && (*q.EventID < 1 || cursor != nil || limit != nil || q.PageCursor != nil) ||
		q.SourceInstance != nil && (q.EventID == nil || !ValidSHA(ports.SHA256(*q.SourceInstance))) {
		return Error(ports.ErrUsage, nil)
	}
	return nil
}
