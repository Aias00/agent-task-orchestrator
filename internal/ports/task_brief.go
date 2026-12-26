package ports

import "context"

const (
	OpTaskBrief   Operation = "task_brief"
	OpTaskChanges Operation = "task_changes"
	OpTaskEvent   Operation = "task_event"

	TaskBriefBytes     = 3072
	TaskBriefMaxRows   = 32
	TaskChangesMaxRows = 100
)

// TaskBriefReader exposes the local-authority read model to CLI and workbench callers.
type TaskBriefReader interface {
	TaskBrief(context.Context, Caller, TaskBriefRequest) (TaskBrief, error)
	TaskChanges(context.Context, Caller, TaskChangesRequest) (TaskChanges, error)
	TaskEvent(context.Context, Caller, TaskEventRequest) (LifecycleEntry, error)
}

type TaskBriefRequest struct {
	Repo          *RepoAlias
	LocalRepoPath *string // trusted local CLI only
	Expand        bool
	Limit         int
}

type TaskBrief struct {
	Scope      string         `json:"scope"`
	Tasks      []TaskBriefRow `json:"tasks"`
	Considered int            `json:"considered"`
	Omitted    int            `json:"omitted"`
	Unknown    int            `json:"unknown"`
	Partial    bool           `json:"partial,omitempty"`
	Next       string         `json:"next"`
}

type TaskBriefRow struct {
	Task       TaskID         `json:"task_id"`
	State      string         `json:"state"`
	Activity   string         `json:"activity"`
	Goal       string         `json:"objective,omitempty"`
	GoalTask   TaskID         `json:"goal_task_id,omitempty"`
	Action     string         `json:"action,omitempty"`
	ActionTask TaskID         `json:"action_task_id,omitempty"`
	Blocker    ErrorCode      `json:"blocker,omitempty"`
	Stage      string         `json:"stage,omitempty"`
	Attempt    Attempt        `json:"attempt,omitempty"`
	Run        RunID          `json:"run_id,omitempty"`
	Event      string         `json:"event_id,omitempty"`
	Progress          map[string]int           `json:"progress,omitempty"`
	DeliveryReminders []RemoteDeliveryReminder `json:"delivery_reminders,omitempty"`
	Next              string                   `json:"next"`
}

type TaskChangesRequest struct {
	Task  TaskID
	Since string
	Limit int
}

type TaskChanges struct {
	Task           TaskID           `json:"task_id"`
	Events         []LifecycleEntry `json:"events"`
	NextCursor     string           `json:"next_cursor"`
	HasMore        bool             `json:"has_more"`
	Gap            *TimelineGap     `json:"gap,omitempty"`
	ResyncRequired bool             `json:"resync_required,omitempty"`
	Next           string           `json:"next,omitempty"`
}

type TaskEventRequest struct {
	Task  TaskID // required for a legacy numeric event ID
	Event string
}
