package ports

import (
	"encoding/json"
	"time"
)

// BoardObservation is a bounded summary from the execution node's durable
// state. TaskID is local to the reporting node. The receiver resolves the
// public identity via the frozen placement and checks the current run.
type BoardObservation struct {
	ExecutionBinding
	Cursor            EventID               `json:"cursor"`
	Revision          Revision              `json:"revision"`
	Stage             string                `json:"stage,omitempty"`
	StageSince        *time.Time            `json:"stage_since,omitempty"`
	ChecksOnly        bool                  `json:"checks_only,omitempty"`
	RunActive         bool                  `json:"run_active,omitempty"`
	ActiveWorker      *bool                 `json:"active_worker,omitempty"`
	ActiveWorkerAt    *time.Time            `json:"active_worker_at,omitempty"`
	Activity          string                `json:"activity,omitempty"`
	DiffUnavailableAt *time.Time            `json:"diff_unavailable_at,omitempty"`
	Questions         []BoardQuestion       `json:"questions,omitempty"`
	QuestionsPartial  bool                  `json:"questions_partial,omitempty"`
	Product           *BoardVerifiedProduct `json:"product,omitempty"`
	ExecutionCount    int                   `json:"execution_count"`
	WorkerStarts      *int                  `json:"worker_starts,omitempty"`
	HostCheck         *HostCheckGuidance    `json:"host_check_handoff,omitempty"`
	Stall             *StallObservation     `json:"stall,omitempty"`
}

type StallObservation struct {
	AlertID    string    `json:"alert_id"`
	ObservedAt time.Time `json:"observed_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// BoardVerifiedProduct summarizes only effective proof for the sampled run.
type BoardVerifiedProduct struct {
	ID             ProductID  `json:"product_id"`
	InputSHA       SHA256     `json:"input_sha256,omitempty"`
	ManifestSHA    SHA256     `json:"manifest_sha256,omitempty"`
	ChecksPassedAt *time.Time `json:"checks_passed_at,omitempty"`
	ReviewerSHA    SHA256     `json:"reviewer_sha256,omitempty"`
}

type BoardQuestion struct {
	Topic        json.RawMessage     `json:"notice_topic,omitempty"`
	ReviewBudget bool                `json:"review_budget,omitempty"`
	ID           RequestID           `json:"question_id"`
	Occurrence   *DecisionOccurrence `json:"occurrence,omitempty"`
	OpenedAt     *time.Time          `json:"opened_at,omitempty"`
}

const (
	BoardObservationBatchSize = 100
	BoardQuestionLimit        = 16
)

// ClusterBoardReadScope describes the caller's existing grants. Storage uses
// it to discard inaccessible authority rows before loading their summaries.
type ClusterBoardReadScope struct {
	Principal    PrincipalID
	Repositories map[NodeID]map[RepoAlias]bool
	Human        bool
}

type ClusterBoardAuthorityView struct {
	Now          time.Time
	Sequence     Revision
	Tasks        []ClusterTask
	Parents      []ParentSnapshot
	Projects     map[TaskID]ProjectID
	Nodes        map[NodeID]NodeObservation
	Observations map[TaskID]ClusterBoardObservation
	Phases       map[TaskID]BoardAuthorityPhase
}

type ClusterBoardObservation struct {
	BoardObservation
	Node       NodeBinding
	ObservedAt time.Time
}

type BoardAuthorityPhase struct {
	State      TaskState
	RunID      *RunID
	Generation *Generation
	Stop       bool
	Since      time.Time
}
