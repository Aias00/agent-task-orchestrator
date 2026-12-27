package contract

import (
	"regexp"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const MaxTimelineEventKinds = 32

var timelineEventKind = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// NormalizeEventKinds validates the whitelist and returns its canonical form.
func NormalizeEventKinds(kinds []string) ([]string, error) {
	if err := validateEventKinds(kinds); err != nil || len(kinds) == 0 {
		return nil, err
	}
	out := slices.Clone(kinds)
	slices.Sort(out)
	return slices.Compact(out), nil
}

func validateEventKinds(kinds []string) error {
	if len(kinds) > MaxTimelineEventKinds {
		return Error(ports.ErrUsage, nil)
	}
	for _, kind := range kinds {
		if !timelineEventKind.MatchString(kind) {
			return Error(ports.ErrUsage, nil)
		}
	}
	return nil
}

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
		q.EventID != nil && (*q.EventID < 1 || cursor != nil || limit != nil || q.PageCursor != nil || len(q.EventKinds) != 0) ||
		q.SourceInstance != nil && (q.EventID == nil || !ValidSHA(ports.SHA256(*q.SourceInstance))) {
		return Error(ports.ErrUsage, nil)
	}
	return validateEventKinds(q.EventKinds)
}
