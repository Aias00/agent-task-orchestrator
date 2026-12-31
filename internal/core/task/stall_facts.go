package task

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// StallBinding identifies one authorized snapshot. Run and Attempt identify
// the observation, which may differ from the producer on a verification-only run.
type StallBinding struct {
	// ProductStatus distinguishes an open dispatch from missing product evidence.
	ProductStatus string `json:"product_status,omitempty"`
	// An empty Run requires positive evidence when execution would otherwise
	// be expected. A planned admission is never an active run.
	ParentGraph   bool              `json:"parent_graph,omitempty"`
	Undispatched  bool              `json:"undispatched,omitempty"`
	PlannedRun    ports.RunID       `json:"planned_run_id,omitempty"`
	Task          ports.TaskID      `json:"task_id"`
	Child         ports.TaskID      `json:"child_task_id,omitempty"`
	Generation    *ports.Generation `json:"generation,omitempty"`
	Run           ports.RunID       `json:"run_id,omitempty"`
	Revision      *ports.Revision   `json:"revision,omitempty"`
	GraphRevision ports.SHA256      `json:"graph_revision,omitempty"`
	Attempt       ports.Attempt     `json:"attempt,omitempty"`
	Dispatch      ports.EventID     `json:"dispatch_id,omitempty"`
	Product       ports.ProductID   `json:"product_id,omitempty"`
	Base          ports.GitOID      `json:"base,omitempty"`
	InputRevision *ports.Revision   `json:"input_revision,omitempty"`
	InputDigest   ports.SHA256      `json:"input_sha256,omitempty"`
}

type StallEvidenceRef struct {
	StallBinding
	Source   string           `json:"source"`
	Instance ports.InstanceID `json:"source_instance,omitempty"`
	Event    ports.EventID    `json:"event_id,omitempty"`
	Group    int64            `json:"group_id,omitempty"`
	Round    int              `json:"round,omitempty"`
}

type StallGap struct {
	Criterion string            `json:"criterion_id,omitempty"`
	Scope     string            `json:"scope"`
	Reason    string            `json:"reason"`
	Critical  bool              `json:"critical,omitempty"`
	Ref       *StallEvidenceRef `json:"ref,omitempty"`
}

// Effective limits come from the runtime stage (including review continuation
// grants). Nil is unavailable. Omit both review fields when review is inapplicable.
type StallCounters struct {
	// Nil counters are unknown unless the dimension is explicitly inapplicable.
	ReviewApplicable     *bool `json:"review_applicable,omitempty"`
	VerificationFailures *int  `json:"verification_failures,omitempty"`
	MaxAttempts          *int  `json:"max_attempts,omitempty"`
	ExecutionFailures    *int  `json:"execution_failures,omitempty"`
	MaxExecutionFailures *int  `json:"max_execution_failures,omitempty"`
	ReviewReworks        *int  `json:"review_rework_rounds,omitempty"`
	MaxReviewRounds      *int  `json:"max_review_rounds,omitempty"`
}

type StallRetry struct {
	StallCounters
	RepeatedKind  string `json:"repeated_kind,omitempty"`
	Streak        *int   `json:"no_progress_streak,omitempty"`
	MaxNoProgress *int   `json:"max_no_progress,omitempty"`
	Progress      *bool  `json:"progress_made,omitempty"`
}

type StallBudget struct {
	StallCounters
	VerificationLeft *int `json:"verification_failures_left"`
	ExecutionLeft    *int `json:"execution_failures_left"`
	ReviewLeft       *int `json:"review_rounds_left"`
}

type StallQuestion struct {
	// Set by the snapshot join when an answer or replacement closed the request.
	Closed  bool             `json:"closed,omitempty"`
	ID      ports.RequestID  `json:"request_id"`
	Kind    string           `json:"kind"`
	Text    string           `json:"text"`
	Options []string         `json:"options"`
	Ref     StallEvidenceRef `json:"ref"`
}

// ID is a stable participant reference. Display names, providers and models
// must never be used as substitutes for an absent ID.
type StallParticipant struct {
	ID  string           `json:"id,omitempty"`
	Ref StallEvidenceRef `json:"ref"`
}

type StallBlocker struct {
	File     string `json:"file"`
	Category string `json:"category"`
	Title    string `json:"title"`
}

// StallReview binds the final individual or group verdict to the actual
// review run. Producer identifies the original attempt on a same-product
// recheck. Leave it zero for a changed product with no producing attempt.
type StallReview struct {
	Ref      StallEvidenceRef `json:"ref"`
	Producer StallEvidenceRef `json:"producer"`
	Complete bool             `json:"complete"`
	Blockers []StallBlocker   `json:"blockers,omitempty"`
}

type StallRound struct {
	Ref StallEvidenceRef `json:"ref"`
	// PreviousDispatch is set only for a proven adjacent repair. The first
	// round is a baseline. Findings must be the aggregate blocking verdict.
	PreviousDispatch ports.EventID  `json:"previous_dispatch_id,omitempty"`
	Before           ports.GitOID   `json:"before_tree,omitempty"`
	After            ports.GitOID   `json:"after_tree,omitempty"`
	Files            []string       `json:"files,omitempty"`
	DiffComplete     bool           `json:"diff_complete"`
	ReviewComplete   bool           `json:"review_complete"`
	Blockers         []StallBlocker `json:"blockers,omitempty"`
}

type StallDelta struct {
	ReviewRef      *StallEvidenceRef `json:"review_ref,omitempty"`
	ReviewComplete bool              `json:"review_complete"`
	Touched        []StallBlocker    `json:"touched_blockers,omitempty"`
	Ref            StallEvidenceRef  `json:"ref"`
	SameTree       *bool             `json:"same_tree"`
	Files          []string          `json:"files,omitempty"`
	TouchesBlocker *bool             `json:"touches_blocker"`
	Added          []StallBlocker    `json:"added,omitempty"`
	Resolved       []StallBlocker    `json:"resolved,omitempty"`
	Open           []StallBlocker    `json:"open,omitempty"`
}

type StallRevalidation struct {
	// Frozen member observation limit, independent of worker counters.
	MaxAttempts *int            `json:"max_attempts,omitempty"`
	First       ports.ErrorCode `json:"first_error"`
	Step        string          `json:"first_step"`
	Since       time.Time       `json:"since"`
	Last        ports.ErrorCode `json:"last_error"`
	LastStep    string          `json:"last_step"`
	Failures    int             `json:"failures"`
	Next        *time.Time      `json:"next,omitempty"`
}

// StallEvidence is the authorized, already joined chain only. Optional history
// gaps must be scoped to the affected rounds, never converted to empty diffs.
type StallEvidence struct {
	StopRequested bool `json:"stop_requested,omitempty"`

	// Verified preparation of this run, including a pause before dispatch.
	Continuation       *ports.ReviewContinuation      `json:"review_continuation,omitempty"`
	Binding            StallBinding                   `json:"binding"`
	Historical         bool                           `json:"historical"`
	Refs               []StallEvidenceRef             `json:"evidence_refs"`
	Missing            []StallGap                     `json:"missing_evidence"`
	State              ports.TaskState                `json:"state"`
	Reason             ports.ErrorCode                `json:"reason,omitempty"`
	Uncertainty        ports.ErrorCode                `json:"uncertainty,omitempty"`
	Stage              string                         `json:"stage_id,omitempty"`
	Retry              StallRetry                     `json:"retry"`
	VerificationOnly   bool                           `json:"verification_only,omitempty"`
	Verification       *ports.VerificationDisposition `json:"verification,omitempty"`
	Question           *StallQuestion                 `json:"pending_question,omitempty"`
	Author             *StallParticipant              `json:"author_worker,omitempty"`
	RetainedProduct    ports.ProductID                `json:"retained_product_id,omitempty"`
	Revalidation       *StallRevalidation             `json:"revalidation_state,omitempty"`
	LastRevalidation   *StallRevalidation             `json:"last_revalidation,omitempty"`
	AffectedDependents []ports.TaskID                 `json:"affected_dependents,omitempty"`
	WaitingFor         []ports.DependencyExplanation  `json:"waiting_for,omitempty"`
}

type StallFacts struct {
	Policy                ports.VerificationPolicy `json:"policy,omitempty"`
	FailureEvent          ports.EventID            `json:"failure_event_id,omitempty"`
	SessionFault          bool                     `json:"session_or_protocol_fault,omitempty"`
	PersistentWorkerFault bool                     `json:"same_worker_environment_excluded,omitempty"`
	RepairEligible        bool                     `json:"repair_eligible,omitempty"`

	StallEvidence
	// The caller supplies only current, independently bound failure evidence.
	Diagnostic     *ports.CheckDiagnostic `json:"diagnostic,omitempty"`
	Reviews        []StallReview          `json:"reviews,omitempty"` // oldest first, aggregate verdicts
	DependencyHold bool                   `json:"dependency_hold,omitempty"`
	Rounds         []StallRound           `json:"rounds,omitempty"` // oldest first
	Reviewers      []StallParticipant     `json:"reviewers,omitempty"`
}

// StallDiagnostic excludes probe data, output digests and failure identifiers.
type StallDiagnostic struct {
	Code     ports.ErrorCode `json:"code"`
	ExitCode int             `json:"returncode"`
}

type StallDiagnosis struct {
	Policy                ports.VerificationPolicy `json:"policy,omitempty"`
	FailureEvent          ports.EventID            `json:"failure_event_id,omitempty"`
	SessionFault          bool                     `json:"session_or_protocol_fault,omitempty"`
	PersistentWorkerFault bool                     `json:"same_worker_environment_excluded,omitempty"`
	RepairEligible        bool                     `json:"repair_eligible,omitempty"`

	Diagnostic    *StallDiagnostic `json:"diagnostic,omitempty"`
	ReviewHistory []StallReview    `json:"review_history"`
	StallEvidence
	Category           string             `json:"category"`
	SummaryReasons     []string           `json:"summary_reasons"`
	Constraints        []string           `json:"constraints"`
	RemainingBudget    StallBudget        `json:"remaining_budget"`
	RecommendedAction  string             `json:"recommended_action"`
	AlternativeActions []string           `json:"alternative_actions"`
	Attribution        string             `json:"attribution"`
	ReviewParticipants []StallParticipant `json:"review_participants"`
	OpenBlockers       []StallBlocker     `json:"open_blockers"`
	AttemptDeltas      []StallDelta       `json:"attempt_deltas"`
}
