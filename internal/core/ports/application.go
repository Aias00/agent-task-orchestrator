package ports

import (
	"context"
	"time"
)

// RawSpec carries the validated object and its request bytes before new-spec
// normalization. Historical replay can precede current new-intent validation.
type SpecSource struct {
	RepoAlias     RepoAlias
	LocalRepoPath string // CLI only
	SpecDirectory string // CLI only
	Node          *NodeID
	RawSpec       JSONDocument
	RetryFrom     *RetrySource `json:"-"` // Explicit standalone local replacement.
	// ExpectedNodeInstances fences selection for a persisted project dispatch.
	ExpectedNodeInstances map[NodeID]InstanceID `json:"-"`
}

type RetrySource struct {
	Task   TaskID `json:"task_id"`
	Run    RunID  `json:"run_id"`
	Commit GitOID `json:"commit,omitempty"`
}

type RetryRelation struct {
	Source      RetrySource `json:"source"`
	Replacement TaskID      `json:"replacement_task_id"`
}

type RetryLineage struct {
	Predecessor  *RetryRelation  `json:"predecessor,omitempty"`
	Replacements []RetryRelation `json:"replacements,omitempty"`
}

type SubmitRequest struct {
	SpecSource
	Key        *RequestKey // CLI may omit; network submissions require a key.
	Foreground bool        // Standalone local CLI only.
	After      TaskID      // Standalone local CLI only.
	// ExpectedRepository is an internal admission fence for a persisted local outbox.
	ExpectedRepository *Repository
}

type Mutation struct {
	Target TaskTarget
	Key    *RequestKey
}

type ResumeRequest struct {
	Mutation
	ReuseWorktree RunID // Explicit local parent continuation of this stopped run.
	Automatic     bool  // Internal repair and historical replay. A durable STOP is never cleared.
	Force         bool  // Local operator explicitly reopens a parked host-check worker.
	Foreground    bool
	Expected      *ResumeBinding
}

// ResumeBinding pins a resumed task to the execution the user reviewed.
type ResumeBinding struct {
	OnlyIfBlocked bool        `json:"only_if_blocked,omitempty"`
	Run           *RunID      `json:"run_id"`
	Generation    *Generation `json:"generation"`
	Epoch         *Epoch      `json:"control_epoch"`
}

// Matches checks the same fenced run and generation at command admission
// and when the parent authority applies the command.
func (expected ResumeBinding) Matches(parent ParentSnapshot, member *ChildSnapshot) bool {
	if expected.OnlyIfBlocked && (parent.Stop || member == nil && parent.Status != "blocked" || member != nil && member.State != "blocked") {
		return false
	}
	if expected.Epoch == nil || *expected.Epoch != parent.Epoch {
		return false
	}
	if member == nil {
		return expected.Run == nil && expected.Generation == nil
	}
	return Equal(expected.Run, member.RunID) && Equal(expected.Generation, &member.Generation)
}

type RecoverRequest struct {
	Mutation
	RunID          RunID
	RecoveryToken  SHA256
	EvidenceSHA256 SHA256
}

type AnswerRequest struct {
	Mutation
	QuestionID   RequestID
	Answer       string
	OccurrenceID string
	Actor        Caller // Injected by the authenticated application or node command.
}

type AcceptanceBinding struct {
	ProductID   ProductID
	RunID       RunID
	Generation  Generation
	InputSHA256 SHA256
}

type AcceptRequest struct {
	Mutation
	Binding         *AcceptanceBinding // Explicit DAG binding for clients without an occurrence ID.
	OccurrenceID    string
	Actor           Caller     // Injected by the authenticated application or node command.
	Note            []byte     // CLI may read an authorized evidence file.
	ExpectedProduct *ProductID // Standalone node command witness, set by cluster admission.
}

type ResolveRequest struct {
	Mutation
	Commit GitOID
}

type LandRequest struct {
	// ExpectedInputs is supplied only by the execution node after admission.
	ExpectedInputs *InputSnapshot `json:"-"`
	TaskID         TaskID
	Push           bool
	ForceReview    bool
	Key            *RequestKey
}

// Arguments keeps the original idempotency digest for ordinary land requests.
func (r LandRequest) Arguments() map[string]any {
	args := map[string]any{"push": r.Push}
	if r.ForceReview {
		args["force_review"] = true
	}
	return args
}

type RecheckRequest struct {
	TaskID     TaskID
	ChecksOnly bool
	Key        *RequestKey
	Retained   *RetainedProductTarget
}

// RetainedProductTarget selects a pinned local member for evidence verification.
// It never requests a new run.
type RetainedProductTarget struct {
	ChildTaskID TaskID
	RunID       RunID
	ProductID   ProductID
}

type CleanupRequest struct {
	TaskID  TaskID
	Confirm bool
	Key     *RequestKey
}

type AskRequest struct {
	TaskID        TaskID
	Key           *RequestKey
	Kind          string
	Question      string
	Reason        string
	Continuation  *string
	PurposeRef    *string
	Clarification *ClarificationPrompt `json:"clarification,omitempty"`
}

type ReviewerRequest struct {
	TaskID   TaskID
	Key      *RequestKey
	MemberID *string
	Agent    AgentSelection
	Evidence *string
}

type DrainMode string

const (
	Drain DrainMode = "drain"
	Open  DrainMode = "open"
)

type DrainRequest struct {
	Key  *RequestKey // Optional for trusted local system drain.
	Mode DrainMode
}

type SubmissionReceipt struct {
	Task                   TaskBinding
	RunID                  *RunID
	Command                *CommandID
	Children               []TaskBinding
	Final                  *TaskBinding
	Detail                 JSONDocument // Versioned transport-specific data such as foreground completion.
	InterventionRepository *Repository  `json:"-"`
}

type ControlReceipt struct {
	Task    TaskBinding
	RunID   *RunID
	Command *CommandID
	State   EffectState
	Detail  JSONDocument // Operation-specific retained receipt, codec-owned shape.
}

type TaskCommands interface {
	Submit(context.Context, Caller, SubmitRequest) (SubmissionReceipt, error)
	Stop(context.Context, Caller, Mutation) (ControlReceipt, error)
	Resume(context.Context, Caller, ResumeRequest) (ControlReceipt, error)
	Recover(context.Context, Caller, RecoverRequest) (ControlReceipt, error)
	Answer(context.Context, Caller, AnswerRequest) (ControlReceipt, error)
	Accept(context.Context, Caller, AcceptRequest) (ControlReceipt, error)
	Resolve(context.Context, Caller, ResolveRequest) (ControlReceipt, error)
	InputAdd(context.Context, Caller, InputAddRequest) (InputRecord, error)
	ReceiptAck(context.Context, Caller, ReceiptAckRequest) (ConsumerPosition, error)
	Land(context.Context, Caller, LandRequest) (ControlReceipt, error)
	Recheck(context.Context, Caller, RecheckRequest) (ControlReceipt, error)
	Cleanup(context.Context, Caller, CleanupRequest) (ControlReceipt, error)
	Ask(context.Context, Caller, AskRequest) (Question, error)
	SetReviewer(context.Context, Caller, ReviewerRequest) (ControlReceipt, error)
	SetDrain(context.Context, Caller, DrainRequest) (RuntimeReport, error)
}

type ListRequest struct {
	// LocalRepository is a canonical checkout bound by the trusted desktop CLI.
	LocalRepository *Repository `json:"-"`
	// Internal credential binding for unified list pagination.
	ViewBinding   SHA256 `json:"-"`
	HistoryView   TaskHistoryView
	Repo          *RepoAlias
	LocalRepoPath *string // CLI only
	ParentTaskID  *TaskID
	Node          *NodeID
	Cursor        *TaskID
	Limit         *int
}

type TaskList struct {
	Authority  Authority `json:"-"`
	ViewDigest SHA256    `json:"-"`
	Tasks      []TaskSummary
	NextCursor *TaskID
	HasMore    bool
}

type StatusRequest struct {
	Activity     *ActivityQuery `json:",omitempty"`
	Target       TaskTarget
	CheckHistory bool
	Surface      bool `json:"-"` // Includes the frozen parent and member bindings for task surfaces.
	Commands     InputPage
	Overview     bool `json:"-"` // Parent checkpoint projection on the controller.
	// Workbench restriction applied before projecting remote command history.
	HideAnswers bool `json:"-"`
	// A personal workbench may have narrower recovery permissions than its peer.
	HideRecovery bool `json:"-"`
	// Bound by the local REST gateway to its authenticated principal.
	ResultBinding string `json:"-"`
	// Set by the authorized host, never by public status request parsing.
	IncludeRecovery          bool `json:",omitempty"`
	VerifyRequirementProduct bool `json:",omitempty"`
}

type DiffRequest struct {
	Target  TaskTarget
	Stat    bool
	Attempt *AttemptSelector `json:",omitempty"`
}

type TraceRequest struct {
	Target TaskTarget
	Cursor *EventID
	Limit  *int

	Timeline      *TimelineQuery `json:",omitempty"`
	InputReceipts bool           `json:",omitempty"` // Internal evidence projection selected by the task surface.
}

// Nil paging input selects legacy recent-200. The codec emits page metadata
// only for an explicit cursor or limit. The event ID is scoped to the task.
type TraceView struct {
	TaskID     TaskID       `json:",omitempty"`
	Member     *TaskBinding `json:"-"`
	RunID      *RunID
	Execution  *ExecutionView
	Events     []Event
	Paginated  bool
	NextCursor *EventID
	HasMore    bool

	Timeline *TimelinePage `json:",omitempty"`
}

type ReviewsRequest struct {
	Target   TaskTarget
	GroupID  *int64
	ReviewID *int64
	MemberID *string
	Section  *ReviewSection
	Page     InputPage
}

type ReviewSection string

const (
	ReviewGroups        ReviewSection = "groups"
	ReviewMembers       ReviewSection = "members"
	ReviewFindings      ReviewSection = "findings"
	ReviewCheckedItems  ReviewSection = "checked_items"
	ReviewResidualRisks ReviewSection = "residual_risks"
	ReviewLegacy        ReviewSection = "legacy"
	ReviewResponses     ReviewSection = "responses"
)

type ReviewPage struct {
	Section    ReviewSection
	Items      []JSONDocument // Section-specific groups/findings/response DTOs from verification.
	NextCursor *int64
	HasMore    bool
	Total      *int64       `json:"-"` // Task-scoped total for the selected historical section.
	Metadata   JSONDocument `json:"-"` // Legacy receipt fields from the same read transaction.
}

type EvidenceSection string

const (
	EvidenceManifest    EvidenceSection = "manifest"
	EvidenceVersionDiff EvidenceSection = "version_diff"
	EvidenceHistory     EvidenceSection = "history"
	EvidenceSpec        EvidenceSection = "spec"
	EvidenceExecution   EvidenceSection = "execution"
	EvidenceChecks      EvidenceSection = "checks"
	EvidenceDiff        EvidenceSection = "diff"
	EvidenceAttempts    EvidenceSection = "attempts"
	EvidenceReviews     EvidenceSection = "reviews"
	EvidenceTrace       EvidenceSection = "trace"
	EvidenceRuntime     EvidenceSection = "runtime"
	EvidenceUsage       EvidenceSection = "usage"
	EvidenceIncidents   EvidenceSection = "incidents"
	EvidenceRunUsage    EvidenceSection = "run_usage"
	EvidenceTimeline    EvidenceSection = "execution_timeline"
	EvidenceDelivery    EvidenceSection = "standalone_delivery"
	EvidenceContext     EvidenceSection = "context"
	EvidenceRunEval     EvidenceSection = "run_eval"
	EvidenceAttribution EvidenceSection = "attribution"
)

const EvidenceStallDiagnosis EvidenceSection = "stall_diagnosis"

const EvidenceMergePreview EvidenceSection = "merge_preview"

type MergePreviewQuery struct {
	Mode        string
	Left, Right string
	Base        GitOID
	Cached      bool
}

type EvidenceRequest struct {
	Preview        *MergePreviewQuery `json:",omitempty"`
	Attempt        *AttemptSelector   `json:",omitempty"`
	Target         TaskTarget
	Section        *EvidenceSection
	Run            *RunID // Optional exact run selection for run usage, delivery and stall diagnosis.
	Cursor         *int64
	Limit          *int
	Stat           bool
	CheckHistory   bool
	GroupID        *int64
	ReviewID       *int64
	MemberID       *string
	ReviewSection  *ReviewSection
	ParentSpecOnly bool `json:"-"` // Local selector for the parent contract rather than aggregate member evidence.

	Timeline *TimelineQuery `json:",omitempty"`
	// RunEnvironment selects execution environment evidence for an exact run.
	RunEnvironment   *RunEnvironmentSelector `json:",omitempty"`
	CheckID          string                  `json:",omitempty"`
	CheckWaitSeconds int                     `json:",omitempty"`
}

type EvidenceView struct {
	Target      TaskBinding
	Section     EvidenceSection
	Document    JSONDocument    // The existing per-section shape plus additive fields.
	Environment *RunEnvironment `json:",omitempty"`
	Timeline    *TimelinePage   `json:",omitempty"`
}

type InboxRequest struct {
	Target *TaskTarget // nil is the trusted local global inbox.
	Page   InputPage
	// CurrentOnly restricts a personal workbench read to the selected task's
	// active non-closed authority state and current run, including questions
	// opened before its first run. Enforced on the authority side without
	// altering the version 1 node RPC JSON schema.
	CurrentOnly bool `json:"-"`
}

type TaskState string
type RunState string

type TaskSummary struct {
	History           *TaskHistorySummary `json:"history,omitempty"`
	PendingAcceptance bool                `json:"pending_acceptance,omitempty"`
	Task              TaskBinding
	State             TaskState
	Blocker           *ErrorCode
	Updated           time.Time
	Dependencies      []TaskID           `json:"-"`
	Followup          *FollowupStatus    `json:"-"`
	ForegroundClosure *ForegroundClosure `json:"-"`
}

type FollowupStatus struct {
	After    TaskID  `json:"after_task_id,omitempty"`
	Sequence EventID `json:"sequence"`
	Reason   string  `json:"reason,omitempty"`
}

type StatusView struct {
	Activity *ActivityPage `json:",omitempty"`
	// Node-to-controller receipts are filtered by caller authority before projection.
	NodeAcceptanceSuggestions map[string]AcceptanceSource `json:",omitempty"`
	Quota                     *QuotaStatus                `json:",omitempty"`
	HostCheckHandoff          *HostCheckGuidance          `json:",omitempty"`
	Intervention              *InterventionNotice         `json:"-"`
	FollowThrough             []NoticeFollowThrough       `json:"-"`
	RetryLineage              *RetryLineage               `json:"retry_lineage,omitempty"`
	RemoteDelivery            []RemoteDeliveryReceipt     `json:"remote_delivery,omitempty"`

	Task            TaskSummary
	TaskRevision    *Revision `json:"-"`
	Run             *RunRecord
	Commands        Page[CommandRecord]
	ParentCommands  *Page[ParentCommand]
	Execution       ExecutionView
	Checks          []CheckReceipt
	CheckFiles      *FrozenCheckFiles `json:"-"`
	Criteria        []CriterionEvidence
	Review          *ReviewReceipt
	Parent          *ParentSnapshot
	SummaryParent   *ParentSnapshot        `json:"-"`
	ParentActivity  *ParentActivitySummary `json:"-"`
	SurfaceMember   *ChildSnapshot         `json:"-"`
	SurfaceStopped  bool                   `json:"-"`
	SurfaceRun      *RunID                 `json:"-"`
	SurfaceNode     *NodeID                `json:"-"`
	NodeObservation *NodeObservation
	Document        JSONDocument // Compatible fields supplied by the projections.

	ParentExceptionInbox []ParentExceptionNotice `json:"-"`
	AcceptanceOccurrence *DecisionOccurrence     `json:",omitempty"`
	RequirementProduct   *RequirementProduct     `json:",omitempty"`
	RequirementCoverage  []RequirementCoverage   `json:"requirement_coverage,omitempty"`
	FinalReviewRejection *FinalReviewRejection   `json:"-"`
}

type ExecutionView struct {
	CheckProgress *CheckProgress      `json:",omitempty"`
	HostCheck     *HostCheckProgress  `json:",omitempty"`
	Verification  *VerificationLedger `json:",omitempty"`
	Policy        string
	Source        string
	At            *time.Time
	Current       bool
	Activity      Observation
	Inputs        InputProgress
	Handoff       *Handoff
	Environment   *RunEnvironment `json:",omitempty"`
	InputCoverage *InputCoverage
	Explanation   Explanation
}

type Explanation struct {
	State        string
	Reason       string
	Phase        string
	NextActions  []ActionHint
	Dependencies []DependencyExplanation
	Evidence     []EventRef
}

type ActionHint struct {
	Operation Operation
	Reason    string
	Target    TaskTarget
}

type DependencyExplanation struct {
	TaskID TaskID
	State  string
	Reason string
}

type PendingAcceptance struct {
	Occurrence string
	Product    ProductID
	Run        RunID
	Generation Generation
	Input      SHA256
}

type TaskQueries interface {
	PendingAcceptance(context.Context, Caller, TaskTarget, StatusView) (*PendingAcceptance, error)
	Repositories(context.Context, Caller) ([]RepoAlias, error)
	Validate(context.Context, Caller, SpecSource) (ValidationReceipt, error)
	List(context.Context, Caller, ListRequest) (TaskList, error)
	Status(context.Context, Caller, StatusRequest) (StatusView, error)
	Diff(context.Context, Caller, DiffRequest) (DiffView, error)
	Trace(context.Context, Caller, TraceRequest) (TraceView, error)
	Reviews(context.Context, Caller, ReviewsRequest) (ReviewPage, error)
	Evidence(context.Context, Caller, EvidenceRequest) (EvidenceView, error)
	Inbox(context.Context, Caller, InboxRequest) (Page[Question], error)
	DecisionReceipt(context.Context, Caller, DecisionRequest) (DecisionReceipt, error)
	InputList(context.Context, Caller, InputListRequest) (InputListView, error)
	Receipts(context.Context, Caller, ReceiptsRequest) (ReceiptsView, error)
	Binding(context.Context, Caller, TaskID) (AgentBinding, error)
	RuntimeStatus(context.Context, Caller) (RuntimeReport, error)
	Nodes(context.Context, Caller) ([]NodeObservation, error)
	Artifact(context.Context, Caller, TaskID) (ArtifactManifest, error)
	ArtifactRead(context.Context, Caller, ArtifactReadRequest) (ArtifactChunk, error)
}

type AgentBinding struct {
	TaskID   TaskID
	Worker   AgentSelection
	Reviewer *ReviewerConfig
	Origin   SubmissionOrigin
}

type SubmissionOrigin struct {
	Kind      string
	SessionID *string
}

const ReviewBudgetQuestion = "review_budget"

type Question struct {
	ID            RequestID
	TaskID        TaskID
	Command       *CommandID `json:",omitempty"`
	RunID         *RunID
	Kind          string
	Text          string
	Reason        string
	State         string
	Continuation  *string
	PurposeRef    *string
	Answer        *string
	OpenedAt      time.Time
	ResolvedAt    *time.Time
	Occurrence    *DecisionOccurrence  `json:",omitempty"`
	Decision      *DecisionReceipt     `json:",omitempty"`
	Clarification *ClarificationPrompt `json:"clarification,omitempty"`

	AnswerRequestSHA256 SHA256 `json:"-"` // Private binding to the request that recorded the answer.
}

type Operation string

const (
	OpRuntimeStatus Operation = "runtime_status"
	OpRuntimeDrain  Operation = "runtime_drain"
	OpRepositories  Operation = "repositories"
	OpWorktreeFacts Operation = "worktree_facts"
	OpValidate      Operation = "validate"
	OpSubmit        Operation = "submit"
	OpList          Operation = "list"
	OpActivity      Operation = "activity"
	OpStatus        Operation = "status"
	OpTaskSurface   Operation = "task_surface"
	OpDiff          Operation = "diff"
	OpReviews       Operation = "reviews"
	OpTrace         Operation = "trace"
	OpStop          Operation = "stop"
	OpRecover       Operation = "recover"
	OpResume        Operation = "resume"
	OpInputAdd      Operation = "input_add"
	OpInputList     Operation = "input_list"
	OpReceipts      Operation = "receipts"
	OpReceiptAck    Operation = "receipt_ack"
	OpInbox         Operation = "inbox"
	OpAnswer        Operation = "answer"
	OpAccept        Operation = "accept"
	OpResolve       Operation = "resolve"
	OpEvidence      Operation = "evidence"
	OpNodes         Operation = "nodes"
	OpArtifact      Operation = "artifact"
	OpArtifactRead  Operation = "artifact_read"
	OpLand          Operation = "land"
	OpRecheck       Operation = "recheck"
	OpCleanup       Operation = "cleanup"
	OpAsk           Operation = "ask"
	OpSetReviewer   Operation = "set_reviewer"
	OpBinding       Operation = "binding"
)

type HealthView struct {
	Authority Authority
	Cluster   *ClusterID
	Schema    *int
	Database  string
	Status    string
}

type ServiceHealth interface {
	Health(context.Context, Caller) (HealthView, error)
}

type ValidationReceipt struct {
	Spec                   *FrozenSpec
	Parent                 *ParentDefinition
	Preview                JSONDocument // Existing authorized preview per surface and topology.
	ParentOriginRepository *Repository  `json:"-"` // Private policy lookup for a redacted parent preview.
}

const OpDecisionReceipt Operation = "decision_receipt"

// DecisionOccurrence identifies the immutable question or product displayed to
// an operator. ID is an opaque versioned binding, scoped to its task authority.
type DecisionOccurrence struct {
	Version     int         `json:"version"`
	ID          string      `json:"occurrence_id"`
	Kind        CommandKind `json:"kind"`
	TaskID      TaskID      `json:"task_id"`
	QuestionID  RequestID   `json:"question_id,omitempty"`
	ProductID   ProductID   `json:"product_id,omitempty"`
	RunID       *RunID      `json:"run_id"`
	Generation  *Generation `json:"generation"`
	InputSHA256 SHA256      `json:"input_sha256,omitempty"`
}

type DecisionReceipt struct {
	Version    int                `json:"version"`
	ID         string             `json:"receipt_id"`
	State      string             `json:"state"`
	Occurrence DecisionOccurrence `json:"occurrence"`
	Actor      PrincipalID        `json:"actor_ref"`
	Origin     Origin             `json:"origin,omitempty"`
	RecordedAt float64            `json:"recorded_at"`
}

type DecisionRequest struct {
	Target       TaskTarget
	OccurrenceID string
}

// DecisionRows reads committed SQLite business facts independently of the
// transport request journal.
type DecisionRows interface {
	ReadDecision(context.Context, TaskID, string) (DecisionReceipt, error)
	ReplayAcceptance(context.Context, TaskID, AcceptRequest) (*ControlReceipt, error)
}
