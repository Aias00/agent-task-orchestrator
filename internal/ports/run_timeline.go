package ports

const TimelineVersion = 1
const TimelineCursorMax = 2048
const NodeControllerPrincipal PrincipalID = "@node-controller"

// A nil TimelineQuery selects the historical numeric trace contract.
type TimelineQuery struct {
	Version        *int        `json:",omitempty"`
	RunID          *RunID      `json:",omitempty"`
	EventID        *EventID    `json:",omitempty"`
	PageCursor     *string     `json:",omitempty"`
	SourceInstance *InstanceID `json:",omitempty"`
	EventKinds     []string    `json:"event_kinds,omitempty"`
}

// IsZero reports whether the query has any structured timeline options.
func (q TimelineQuery) IsZero() bool {
	return q.Version == nil && q.RunID == nil && q.EventID == nil && q.PageCursor == nil &&
		q.SourceInstance == nil && len(q.EventKinds) == 0
}

func (r NodeEvidenceRequest) TimelineOptions() *TimelineQuery {
	switch r.Operation {
	case OpTrace:
		if r.Trace != nil {
			return r.Trace.Timeline
		}
	case OpEvidence:
		if r.Evidence != nil {
			return r.Evidence.Timeline
		}
	}
	return nil
}

type TimelineRef struct {
	SourceInstance InstanceID `json:"source_instance"`
	TaskID         TaskID     `json:"task_id"`
	RunID          *RunID     `json:"run_id"`
	EventID        EventID    `json:"event_id"`
}

type TimelineEvent struct {
	ID            EventID               `json:"id"`
	RunID         *RunID                `json:"run_id"`
	Kind          string                `json:"kind"`
	CreatedAt     float64               `json:"created_at"`
	Ref           TimelineRef           `json:"evidence_ref"`
	WorkerBlocker *WorkerBlockerReceipt `json:"worker_blocker,omitempty"`

	WorkerActivity *WorkerProtocolActivity `json:"worker_activity,omitempty"`
}

type TimelineTerminal struct {
	Outcome   TaskState `json:"outcome"`
	SettledAt float64   `json:"settled_at"`
}

type TimelineLifecycle struct {
	Dispatch *TimelineRef      `json:"dispatch"`
	Started  *TimelineRef      `json:"started"`
	Terminal *TimelineTerminal `json:"terminal"`
	Gaps     []string          `json:"gaps"`
}

type TimelineGap struct {
	Reason         string   `json:"reason"`
	LastObservedAt *float64 `json:"last_observed_at,omitempty"`
}

type TimelinePage struct {
	Version          int                `json:"trace_version"`
	TaskID           TaskID             `json:"task_id"`
	RunID            *RunID             `json:"run_id"`
	Generation       *Generation        `json:"generation,omitempty"`
	Source           NodeID             `json:"source"`
	SourceInstance   InstanceID         `json:"source_instance"`
	ObservedAt       float64            `json:"observed_at"`
	HighWatermark    EventID            `json:"high_watermark"`
	Events           []TimelineEvent    `json:"events"`
	Event            *TimelineEvent     `json:"event,omitempty"`
	Lifecycle        *TimelineLifecycle `json:"lifecycle,omitempty"`
	Environment      *RunEnvironmentRef `json:"execution_environment_ref,omitempty"`
	HasMore          bool               `json:"has_more"`
	NextCursor       *string            `json:"next_cursor"`
	CheckpointCursor *string            `json:"checkpoint_cursor"`
	Gap              *TimelineGap       `json:"gap"`
	ResyncRequired   bool               `json:"resync_required,omitempty"`
}
