package ports

import "context"

const OpTaskGoal Operation = "task_goal"

const (
	GoalContinues = "continues"
	GoalRelated   = "related"
)

const (
	TaskGoalTaskLimit      = 100
	TaskGoalCriterionLimit = 64
	TaskGoalMappingLimit   = 32
)

type TaskGoalReader interface {
	TaskGoal(context.Context, Caller, TaskID) (TaskGoalView, error)
}

type TaskGoalMapping struct {
	Original string `json:"original_criterion"`
	Local    string `json:"task_criterion"`
}

// TaskGoalLink binds an operator's mapping to two frozen specifications.
type TaskGoalLink struct {
	Kind       string            `json:"kind"`
	Previous   TaskID            `json:"previous_task_id"`
	Task       TaskID            `json:"task_id"`
	Anchor     TaskID            `json:"anchor_task_id"`
	AnchorSpec SHA256            `json:"-"`
	TaskSpec   SHA256            `json:"-"`
	Covers     []TaskGoalMapping `json:"covers"`
}

type TaskGoalEdge struct {
	From TaskID `json:"from_task_id"`
	To   TaskID `json:"to_task_id"`
	Kind string `json:"kind"`
	Run  RunID  `json:"source_run_id,omitempty"`
}

type TaskGoalView struct {
	Task      TaskID              `json:"task_id"`
	Anchor    TaskID              `json:"anchor_task_id,omitempty"`
	Objective string              `json:"objective,omitempty"`
	Tasks     []TaskGoalProgress  `json:"tasks"`
	Edges     []TaskGoalEdge      `json:"edges"`
	Criteria  []TaskGoalCriterion `json:"criteria"`
	Issues    []string            `json:"issues"`
}

type TaskGoalProgress struct {
	Task       TaskID             `json:"task_id"`
	Status     TaskState          `json:"status"`
	Run        *RunID             `json:"run_id,omitempty"`
	Generation *Generation        `json:"generation,omitempty"`
	Archived   bool               `json:"archived,omitempty"`
	Decisions  []TaskGoalDecision `json:"decisions,omitempty"`
	Next       TaskGoalEntry      `json:"next"`
}

type TaskGoalDecision struct {
	Kind      string  `json:"kind"`
	Run       RunID   `json:"run_id,omitempty"`
	Event     EventID `json:"event_id,omitempty"`
	HistoryID int64   `json:"history_receipt_id,omitempty"`
}

type TaskGoalEntry struct {
	Operation Operation `json:"operation"`
	Task      TaskID    `json:"task_id"`
}

type TaskGoalCriterion struct {
	ID          string             `json:"id"`
	Kind        CriterionKind      `json:"kind"`
	Description string             `json:"description,omitempty"`
	State       string             `json:"state"`
	Evidence    []TaskGoalEvidence `json:"evidence"`
}

type TaskGoalEvidence struct {
	Task         TaskID      `json:"task_id"`
	Criterion    string      `json:"criterion_id"`
	State        string      `json:"state"`
	Reason       string      `json:"reason,omitempty"`
	Source       ProofSource `json:"source,omitempty"`
	Run          *RunID      `json:"run_id,omitempty"`
	Product      *ProductID  `json:"product_id,omitempty"`
	Receipt      string      `json:"receipt_id,omitempty"`
	Generation   *Generation `json:"generation,omitempty"`
	Contribution bool        `json:"contribution,omitempty"`
}
