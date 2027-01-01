package ports

import (
	"context"
	"time"
)

const OpExecutionBoard Operation = "execution_board"

const (
	ExecutionBoardDefaultLimit = 20
	ExecutionBoardMaxLimit     = 50
)

type ExecutionBoardSort string

const (
	BoardCreatedNewest ExecutionBoardSort = "created_desc"
	BoardCreatedOldest ExecutionBoardSort = "created_asc"
	BoardUpdatedNewest ExecutionBoardSort = "updated_desc"
	BoardUpdatedOldest ExecutionBoardSort = "updated_asc"
)

func (s ExecutionBoardSort) Temporal() bool {
	switch s {
	case BoardCreatedNewest, BoardCreatedOldest, BoardUpdatedNewest, BoardUpdatedOldest:
		return true
	}
	return false
}

type TaskLifecycleTimes struct {
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type DisplayPhase string

const (
	PhaseStopping              DisplayPhase = "stopping"
	PhaseStopped               DisplayPhase = "stopped"
	PhaseReconciling           DisplayPhase = "reconciling"
	PhaseAwaitingAcceptance    DisplayPhase = "awaiting_acceptance"
	PhasePassed                DisplayPhase = "passed"
	PhaseBlocked               DisplayPhase = "blocked"
	PhaseNeedsInput            DisplayPhase = "needs_input"
	PhaseAwaitingParentReceipt DisplayPhase = "awaiting_parent_receipt"
	PhaseVerifying             DisplayPhase = "verifying"
	PhaseRunning               DisplayPhase = "running"
	PhaseQueued                DisplayPhase = "queued"
	PhaseWaitingDependency     DisplayPhase = "waiting_dependency"
	PhaseUnknown               DisplayPhase = "unknown"
	PhaseNotifying             DisplayPhase = "notifying" // Parent row only.
)

type ExecutionResponsible string

const (
	ResponsibleNone            ExecutionResponsible = "none"
	ResponsibleExecutionHost   ExecutionResponsible = "execution_host"
	ResponsibleParentScheduler ExecutionResponsible = "parent_scheduler"
	ResponsibleOperator        ExecutionResponsible = "operator"
	ResponsibleController      ExecutionResponsible = "controller"
	ResponsibleHuman           ExecutionResponsible = "human"
	ResponsibleWorker          ExecutionResponsible = "worker"
	ResponsibleReviewer        ExecutionResponsible = "reviewer"
	ResponsibleNode            ExecutionResponsible = "node"
	ResponsibleUpstreamMember  ExecutionResponsible = "upstream_member"
)

// ExecutionBinding identifies the public task and its current run. A nil
// generation represents a standalone task; a nil run can precede dispatch.
type ExecutionBinding struct {
	TaskID     TaskID      `json:"task_id"`
	RunID      *RunID      `json:"run_id"`
	Generation *Generation `json:"generation"`
}

// ExecutionProductBinding pins evidence to one product on that run. InputSHA
// is the current input binding when the authority records one.
type ExecutionProductBinding struct {
	ExecutionBinding
	ProductID ProductID `json:"product_id"`
	InputSHA  SHA256    `json:"input_sha256,omitempty"`
}

type ExecutionRunObservation struct {
	ExecutionBinding
	Current    bool
	Active     bool
	Stage      string
	ChecksOnly bool
}

type ExecutionCheckEvidence struct {
	Binding        ExecutionProductBinding
	PassedCriteria []string // Effective host receipts for the bound product.
}

type ExecutionTechnicalFacts struct {
	CommandCriteria    []string // Frozen acceptance contract, including an explicitly empty set.
	ReviewerConfigured bool
	Checks             *ExecutionCheckEvidence
	ReviewPassed       *ExecutionProductBinding // Effective approval for the frozen reviewer configuration.
}

type ExecutionParentCheckpoint struct {
	WaitingDependency bool
	RecheckPending    bool
	CleanupBlocked    bool
	NeedsRecovery     bool
	Passed            *ExecutionProductBinding // Current authoritative checkpoint receipt, when present.
}

type ExecutionConflictRepair struct {
	State  string
	Reason ErrorCode
}

// ExecutionQuestion contains only the saved open question summary. The
// caller's answer permission must be evaluated for the particular occurrence.
type ExecutionQuestion struct {
	Topic     string
	Item      ActionItem
	CanAnswer bool
}

// ExecutionDependency carries the visible portion of a frozen edge and its
// current handoff. Empty witness fields indicate absent or unavailable evidence.
type ExecutionDependency struct {
	UpstreamTaskID TaskID                   `json:"upstream_task_id,omitempty"`
	UpstreamKey    string                   `json:"upstream_key,omitempty"`
	Expected       string                   `json:"expected_product,omitempty"`
	CriterionID    string                   `json:"criterion_id,omitempty"`
	Product        *ExecutionProductBinding `json:"product,omitempty"`
	Reason         ErrorCode                `json:"reason,omitempty"`
}

type PlannedHandoff struct {
	Provider      string  `json:"provider_child_key"`
	Consumer      string  `json:"consumer_child_key"`
	Relation      string  `json:"relation,omitempty"`
	Deliverable   *string `json:"deliverable"`
	Status        string  `json:"status"`
	AvailableWhen *string `json:"available_when"`
	Hint          string  `json:"hint,omitempty"`
}

type ExecutionReconciliation struct {
	Reason   ErrorCode                `json:"reason,omitempty"`
	Affected []ExecutionDependency    `json:"affected_dependencies,omitempty"`
	Product  *ExecutionProductBinding `json:"product,omitempty"`
}

// ExecutionPhaseFacts combines authoritative task/checkpoint state with
// current-run observations. Nil evidence means the reader cannot establish it.
// Observational gaps must not erase independent authority facts.
type ExecutionPhaseFacts struct {
	NoticeEvidence NoticeEvidence
	ExecutionProductBinding
	ControlEpoch *Epoch
	Kind         TaskKind
	RawStatus    TaskState
	RawReason    ErrorCode // Authority reason, including the standalone blocker when present.
	Title        string
	ChildKey     string
	Node         *NodeID

	StopRequested       bool
	StopSettled         bool // The requested terminal settlement and cleanup are both complete.
	ManualPending       *ExecutionProductBinding
	ManualUnverified    bool // Current approval lacks evidence and cannot be repeated.
	ParentCheckpoint    *ExecutionParentCheckpoint
	BlockingMember      *ExecutionBinding
	ConflictRepair      *ExecutionConflictRepair // Selected and checked against the current conflict by the reader.
	Reconciliation      *ExecutionReconciliation
	Technical           *ExecutionTechnicalFacts
	Questions           []ExecutionQuestion
	Run                 *ExecutionRunObservation
	HostCheck           *HostCheckGuidance
	Intervention        *InterventionNotice
	DependenciesReady   bool // Confirmed for the frozen set, including a known empty set.
	DependenciesPending bool // Also true for a known outstanding edge whose identity is hidden.
	Dependencies        []ExecutionDependency
	WaitingFor          []ExecutionDependency
	Deliverables        []string
	PlannedHandoffs     []PlannedHandoff
	Responsible         ExecutionResponsible // Authority attribution for blocked, reconciling, and queued.

	TaskLifecycleTimes
	Activity       string // Includes quiet independently of the execution phase.
	ActiveWorker   *bool
	ActiveWorkerAt *time.Time
	WorkerStarts   *int
	PhaseSince     *time.Time // Persisted transition time for the projected phase.
	LastObservedAt *time.Time
	ChecksPassedAt *time.Time // Only for the current binding.
	MissingSources []ActionItemGap
	AllowedActions []string // Caller-authorized actions, with answer gated per occurrence.
}

type ExecutionQuestionRef struct {
	Topic        string    `json:"-"`
	ReviewBudget bool      `json:"-"`
	QuestionID   RequestID `json:"question_id"`
	OccurrenceID string    `json:"occurrence_id,omitempty"`
}

type ExecutionCard struct {
	NoticeOutcome        NoticeOutcome  `json:"-"`
	NoticeEvidence       NoticeEvidence `json:"-"`
	RootTaskID           TaskID         `json:"root_task_id"`
	ControlEpoch         *Epoch         `json:"control_epoch,omitempty"`
	CanResumeAfterAnswer bool           `json:"can_resume_after_answer,omitempty"`
	ExecutionBinding
	TaskLifecycleTimes
	ProductID         ProductID            `json:"product_id"`
	Kind              TaskKind             `json:"kind"`
	Title             string               `json:"title,omitempty"`
	ChildKey          string               `json:"child_key,omitempty"`
	Node              *NodeID              `json:"node,omitempty"`
	RawStatus         TaskState            `json:"raw_status"`
	RawReason         ErrorCode            `json:"raw_reason"`
	Reason            ErrorCode            `json:"reason,omitempty"`
	DisplayPhase      DisplayPhase         `json:"display_phase"`
	Responsible       ExecutionResponsible `json:"responsible"`
	NextStep          string               `json:"next_step,omitempty"`
	Review            string               `json:"review"`
	HostCheck         *HostCheckGuidance   `json:"host_check_handoff,omitempty"`
	Intervention      *InterventionNotice  `json:"intervention_notice,omitempty"`
	NeedsIntervention bool                 `json:"needs_intervention,omitempty"`
	BlockerBinding    *ExecutionBinding    `json:"-"`
	BlockerIncident   SHA256               `json:"-"`
	LegacyIncident    SHA256               `json:"-"`
	BlockingMember    *ExecutionBinding    `json:"-"`
	StopFence         bool                 `json:"-"`

	Activity        string                   `json:"activity,omitempty"`
	ActiveWorker    *bool                    `json:"active_worker"`
	ActiveWorkerAt  *time.Time               `json:"active_worker_at"`
	WorkerStarts    *int                     `json:"worker_starts"`
	PhaseSince      *time.Time               `json:"phase_since"`
	LastObservedAt  *time.Time               `json:"last_observed_at"`
	ChecksPassedAt  *time.Time               `json:"checks_passed_at"`
	Dependencies    []ExecutionDependency    `json:"dependencies,omitempty"`
	WaitingFor      []ExecutionDependency    `json:"waiting_for,omitempty"`
	Deliverables    []string                 `json:"deliverables,omitempty"`
	PlannedHandoffs []PlannedHandoff         `json:"planned_handoffs,omitempty"`
	Reconciliation  *ExecutionReconciliation `json:"reconciliation,omitempty"`
	MissingSources  []ActionItemGap          `json:"missing_sources"`
	AssignedToMe    bool                     `json:"assigned_to_me"`
	Questions       []ExecutionQuestionRef   `json:"questions,omitempty"`
	AllowedActions  []string                 `json:"allowed_actions"`
}

// ExecutionBoardQuery supports either a page of roots or a member continuation
// for one visible root. Cursors belong to the authorized query that issued them.
// Limit defaults to ExecutionBoardDefaultLimit and is capped by ExecutionBoardMaxLimit.
type ExecutionBoardQuery struct {
	ProjectID      *ProjectID
	DisplayPhase   DisplayPhase
	Responsible    ExecutionResponsible
	Node           *NodeID
	AssignedToMe   bool
	StandaloneOnly bool `json:",omitempty"`
	Search         string
	Sort           ExecutionBoardSort `json:",omitempty"`
	Cursor         string
	Limit          int
	RootTaskID     *TaskID
	MemberCursor   string
	MemberLimit    int
}

// ExecutionGroupSummary counts the full authorized root group, before member
// pagination. Passed and ChildCount count ordinary frozen members only.
// ActiveWorkers is nil when no active-worker observations are available.
type ExecutionGroupSummary struct {
	Passed          int                 `json:"passed"`
	ChildCount      int                 `json:"child_count"`
	MaxParallel     int                 `json:"max_parallel"`
	ActiveWorkers   *int                `json:"active_workers"`
	ObservedMembers int                 `json:"observed_members"`
	ExecutionCount  int                 `json:"execution_count"`
	WorkerStarts    *int                `json:"worker_starts"`
	MatchedCount    int                 `json:"matched_count"`
	TotalCount      int                 `json:"total_count"`
	WaitingOn       *ExecutionGroupWait `json:"waiting_on,omitempty"`
}

type ExecutionGroupWait struct {
	TaskID      TaskID               `json:"task_id,omitempty"`
	Phase       DisplayPhase         `json:"display_phase"`
	Responsible ExecutionResponsible `json:"responsible"`
	Reason      ErrorCode            `json:"reason,omitempty"`
}

type ExecutionBoardGroupSnapshot struct {
	ProjectID        *ProjectID
	Root             ExecutionPhaseFacts
	RootMatched      bool
	Summary          ExecutionGroupSummary
	Members          []ExecutionPhaseFacts
	FinalAcceptance  *ExecutionPhaseFacts
	NextMemberCursor *string
	MissingSources   []ActionItemGap
}

type ExecutionBoardGroup struct {
	ProjectID        *ProjectID            `json:"project_id"`
	Root             ExecutionCard         `json:"root"`
	RootMatched      bool                  `json:"root_matched"`
	Summary          ExecutionGroupSummary `json:"summary"`
	Members          []ExecutionCard       `json:"members"`
	FinalAcceptance  *ExecutionCard        `json:"final_acceptance"`
	NextMemberCursor *string               `json:"next_member_cursor"`
	MissingSources   []ActionItemGap       `json:"missing_sources"`
}

type ExecutionBoardFilters struct {
	Projects    []ProjectID            `json:"projects"`
	Phases      []DisplayPhase         `json:"display_phases"`
	Responsible []ExecutionResponsible `json:"responsible"`
	Nodes       []NodeID               `json:"nodes"`
}

type ExecutionInsightsBucket struct {
	DisplayPhase DisplayPhase         `json:"display_phase"`
	Responsible  ExecutionResponsible `json:"responsible"`
	Count        int                  `json:"count"`
}

// ExecutionBoardInsights counts distinct matching tasks before either cursor is
// applied. Standalone and Inbox are subsets matching the workbench collections.
type ExecutionBoardInsights struct {
	Matching   []ExecutionInsightsBucket `json:"matching"`
	Standalone []ExecutionInsightsBucket `json:"standalone"`
	Inbox      []ExecutionInsightsBucket `json:"inbox"`
}

type ExecutionBoardSnapshot struct {
	ViewDigest     SHA256
	Sequence       Revision
	Groups         []ExecutionBoardGroupSnapshot
	NextCursor     *string
	AssignedCount  int // Visible answerable questions and blocked tasks the caller can triage.
	Filters        ExecutionBoardFilters
	MissingSources []ActionItemGap
	Insights       *ExecutionBoardInsights
}

type ExecutionBoardPage struct {
	ViewDigest     SHA256                  `json:"authority_view,omitempty"`
	Sequence       Revision                `json:"snapshot_sequence"`
	Groups         []ExecutionBoardGroup   `json:"groups"`
	NextCursor     *string                 `json:"next_cursor"`
	AssignedCount  int                     `json:"assigned_count"`
	Filters        ExecutionBoardFilters   `json:"filters"`
	MissingSources []ActionItemGap         `json:"missing_sources"`
	Insights       *ExecutionBoardInsights `json:"insights,omitempty"`
}

// ExecutionBoardReader reads a bounded, stable root page from persisted
// authority and observation summaries. It must avoid execution-node RPCs.
// Visibility applies before filtering, counts, and pagination, including to
// dependency edges, options, and question occurrences. ProjectID is nil only
// for a root without project ownership. Root ordering uses the task identity
// as its final tie-breaker, and an opaque member cursor is scoped to its root.
// Unknown observations retain their
// last timestamps and carry a gap instead of a synthetic refresh timestamp.
type ExecutionBoardReader interface {
	ReadExecutionBoard(context.Context, Caller, ExecutionBoardQuery) (ExecutionBoardSnapshot, error)
}
