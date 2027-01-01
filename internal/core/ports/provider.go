package ports

import (
	"context"
	"time"
)

type ProviderKind string

const (
	ProviderCodex  ProviderKind = "codex"
	ProviderClaude ProviderKind = "claude"
	ProviderCursor ProviderKind = "cursor"
	ProviderPi     ProviderKind = "pi"
	ProviderDSH    ProviderKind = "dsh"
	ProviderAGY    ProviderKind = "agy"
	ProviderACPX   ProviderKind = "codex_acpx"
)

type WorkerTransport string

const (
	WorkerBatch     WorkerTransport = "batch"
	WorkerAppServer WorkerTransport = "app_server"
)

// RepairItem identifies one obligation in an unchanged review finding.
type RepairItem struct {
	ID          string `json:"item_id"`
	Requirement string `json:"requirement"`
}

// WorkerRepairCheck is a worker claim, never a host check or approval.
type WorkerRepairCheck struct {
	Target      *RepairTarget `json:"target,omitempty"`
	ItemID      string        `json:"item_id"`
	Verified    bool          `json:"verified"`
	Path        string        `json:"path"`
	Lines       string        `json:"lines"`
	Observation string        `json:"observation"`
}

type WorkerRequest struct {
	CriterionIDs   []string
	Structured     bool
	RepairItems    []RepairItem
	QuotaProbe     bool
	QuotaBinding   SHA256
	Dispatch       DispatchIntent
	Worktree       string
	RuntimeDir     string
	Prompt         string
	Sandbox        SandboxPolicy
	Agent          AgentSelection
	ControllerArgs []string
	Hooks          ProviderHooks
	LiveInput      NativeInput

	PostgresProbeCommand string
	LoopbackProbeCommand string
}

type WorkerStatus string

const (
	WorkerCompleted  WorkerStatus = "completed"
	WorkerBlocked    WorkerStatus = "blocked"
	WorkerNeedsInput WorkerStatus = "needs_input"
	WorkerFailed     WorkerStatus = "failed"
)

type WorkerResult struct {
	SelfChecks            []WorkerSelfCheck
	Question              *WorkerQuestion
	ProtocolVersion       int
	RepairChecks          []WorkerRepairCheck
	Termination           *WorkerTerminationDiagnostic
	FailureCause          FailureCause // Normalized from the adapter's terminal evidence.
	FailureBinding        SHA256       // Digest of the witnessed provider and model selection.
	Quota                 *ProviderQuota
	AcceptanceSuggestions []string
	Status                WorkerStatus
	Summary               string
	Blocker               string
	NextStep              string
	ExitCode              *int
	Reported              bool
	FailureCode           *ErrorCode
	AuthWitness           *string
	Native                *NativeTurn
	Metadata              JSONDocument
	TempCleanupFailure    *TempCleanupFailure
	BlockerDetails        *WorkerBlockerDetails

	PreExecutionDiagnostic string // Adapter-authored public text, independent of worker output.
}

// WorkerTerminationDiagnostic records an adapter-witnessed provider/runtime
// termination. It is deliberately separate from ordinary worker prose so the
// runtime can keep execution safety unknown unless an adapter proves that no
// side effect was issued.
type WorkerTerminationDiagnostic struct {
	Code         ErrorCode       `json:"code"`
	Reason       string          `json:"reason"`
	Source       string          `json:"source"`
	Runtime      WorkerTransport `json:"runtime"`
	Execution    string          `json:"execution"`
	SideEffects  string          `json:"side_effects"`
	ExitCode     *int            `json:"exit_code,omitempty"`
	Stdout       string          `json:"stdout,omitempty"`
	Stderr       string          `json:"stderr,omitempty"`
	NoSideEffect bool            `json:"no_side_effect,omitempty"`
}

type FailureCause string

const (
	FailureModelNotFound FailureCause = "MODEL_NOT_FOUND"
	FailureTLSReset      FailureCause = "TLS_CONNECTION_RESET"
	FailureUpstream502   FailureCause = "UPSTREAM_HTTP_502"
)

func (c FailureCause) Known() bool {
	return c == FailureModelNotFound || c == FailureTLSReset || c == FailureUpstream502
}

type WorkerBlockerDetails struct {
	QuestionGapID  string                  `json:"question_gap_id,omitempty"`
	Gaps           []WorkerGap             `json:"gaps,omitempty"`
	Version        int                     `json:"version"`
	Category       string                  `json:"category,omitempty"`
	Missing        []string                `json:"missing,omitempty"`
	Evidence       []WorkerBlockerEvidence `json:"evidence,omitempty"`
	Affected       []string                `json:"affected,omitempty"`
	SuggestedOwner string                  `json:"suggested_owner,omitempty"`
	NextStep       string                  `json:"next_step,omitempty"`
}

type WorkerBlockerEvidence struct {
	Path        string `json:"path"`
	Lines       string `json:"lines,omitempty"`
	Observation string `json:"observation"`
}

type WorkerBlockerReceipt struct {
	Source  string               `json:"source"`
	Run     RunID                `json:"run_id"`
	Event   EventID              `json:"event_id"`
	Details WorkerBlockerDetails `json:"details"`
}

// Only host-generated identifiers and path-free errors enter the public trace.
type TempCleanupFailure struct {
	Directory string
	Reason    string
}

type WorkerAdapter interface {
	RunWorker(context.Context, WorkerRequest) (WorkerResult, error)
}

const WorkerGuidanceFile = "worker-guidance.json"

type ProviderHooks struct {
	WorkerCheck    func(call, key, phase string)
	WorkerGuidance func() string
	WorkerStarted  func(ProcessGroup, WorkerLaunchEnvironment) error
	WorkerWitness  func(context.Context, ProcessGroup, WorkerEnvironmentWitness) error
	Exec           ExecHooks
	Event          func(context.Context, ProviderEvent) error
	Usage          func(context.Context, UsageSample) error

	WorkerPostgresProbe func(context.Context, Observation) error
	WorkerLoopbackProbe func(context.Context, Observation) error
}

type ProviderEvent struct {
	Kind   string
	Run    RunBinding
	Native *NativeTurn
	Input  *LiveInputReceipt
	Detail JSONDocument

	Activity *WorkerProtocolActivity
}

type NativeTurn struct {
	ThreadID string
	TurnID   string
}

type NativeInput interface {
	Offer(context.Context, RunBinding, NativeTurn) (*LiveInputOffer, error)
	BeginDelivery(context.Context, LiveInputOffer) (LiveInputReceipt, error)
	SettleDelivery(context.Context, LiveInputReceipt) error
}

type LiveInputOffer struct {
	Run        RunBinding
	Native     NativeTurn
	Records    []InputRecord
	Through    Revision
	PayloadSHA SHA256
	Authority  JSONDocument // The exact grant that authorized selection.
}

type LiveInputReceipt struct {
	Offer      LiveInputOffer
	RequestID  *RequestID
	State      EffectState
	ObservedAt *time.Time
	Rejection  string // A classified protocol rejection.
	Ref        *EventRef
}

type UsageSample struct {
	Run         RunBinding
	Provider    ProviderKind
	Source      string
	ObservedAt  time.Time
	Input       *int64
	CachedInput *int64
	Output      *int64
	Reasoning   *int64
	Total       *int64
	Detail      JSONDocument
}

type ReviewPhase string

const (
	ReviewInitial  ReviewPhase = "initial"
	ReviewResponse ReviewPhase = "response"
)

type ReviewerRequestBinding struct {
	Run       RunBinding
	Product   ProductID
	ConfigSHA SHA256
	GroupID   *int64
	MemberID  *string
	Round     int
	Phase     ReviewPhase
	InputSHA  SHA256
}

// ReviewPromptFile is relative to the private TMPDIR of one reviewer attempt.
const ReviewPromptFile = "ato-review-request"

type ReviewRequest struct {
	PromptCopy          bool // exact copy of the offered prompt, never raw host evidence
	Previous            []Finding
	Structured          bool
	RepairPaths         []string // Verified changes from the preceding reviewed product only.
	Binding             ReviewerRequestBinding
	Agent               AgentSelection
	Worktree            string
	RuntimeDir          string
	Prompt              string
	SessionMode         string
	ResumeSessionID     *string
	AssessmentsRequired bool
	Hooks               ProviderHooks
	ACP                 ACPJournal
}

type Finding struct {
	ID, Severity, Category, File, Lines, Title, Evidence, RequiredFix string
	Document                                                          JSONDocument // Frozen historical review shape.
}

type ReviewVerdict struct {
	Verdict      string
	Summary      string
	Findings     []Finding
	CheckedItems []string
	Risks        []string
	Assessments  *ReviewAssessments
}

type Assessment struct {
	Conclusion string
	Summary    string
}

type ReviewAssessments struct {
	Requirements    Assessment
	CodeQuality     Assessment
	MissingEvidence []string
}

type FindingResponse struct {
	FindingID   string
	Disposition string
	Rationale   string
}

type ReviewResult struct {
	Draft     JSONDocument `json:"-"` // Validated wire receipt for same-turn corrections only.
	OK        bool
	Code      ErrorCode
	Verdict   *ReviewVerdict
	Responses []FindingResponse
	SessionID *string
	Detail    string
	Metadata  JSONDocument
}

type ReviewAdapter interface {
	RunReview(context.Context, ReviewRequest) (ReviewResult, error)
}

type CapabilityName string

type CapabilityDeclaration struct {
	Name      CapabilityName
	Provider  ProviderKind
	Role      ProcessRole
	Protocol  string
	Supported bool
}

type CapabilityDiagnostic struct {
	Declaration CapabilityDeclaration
	Installed   *bool
	Available   *bool
	Path        *string
	Version     *string
	Reason      *ErrorCode
	Detail      string
	At          *time.Time
	// MissingCodexComponent is a fixed name from standalone package validation, for local doctor only.
	MissingCodexComponent string `json:"-"`
}

type CapabilityWitness struct {
	Declaration CapabilityDeclaration
	Binding     RunBinding
	Node        *NodeBinding
	Native      *NativeTurn
	Ref         EventRef
	State       Observation
	At          time.Time
}

type DoctorRequest struct {
	InspectOnly      bool // Skip executable help probes.
	ProbeVersions    bool
	ProbeDSHProvider *SandboxMode // Explicit live probe only.
}

type DoctorReport struct {
	Declarations       []CapabilityDeclaration
	Diagnostics        []CapabilityDiagnostic
	Witnesses          []CapabilityWitness
	WorkerCapabilities []WorkerCapability        `json:"worker_capabilities,omitempty"`
	WorkerDiagnostics  []WorkerDiagnostic        `json:"worker_diagnostics,omitempty"`
	WorkerReceipts     []WorkerDiagnosticReceipt `json:"worker_receipts,omitempty"`
	WorktreeStorage    *WorkerDiagnosticFact     `json:"worktree_storage,omitempty"`
	RepositoryAccess   *WorkerDiagnosticFact     `json:"repository_access,omitempty"`
}

// DSHCapabilityFacts contains public local installation facts for Node v1.
// Nil versions and compatibility represent missing observations.
type DSHCapabilityFacts struct {
	Installed          bool
	Version            *string
	HeadlessVersion    *string
	BaseVersion        *string
	NodeVersion        *string
	ProtocolCompatible *bool
	DefaultModel       *string
	Models             map[string]DSHModelCapability
	Modes              map[SandboxMode]DSHModeCapability
}

type DSHModelCapability struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type DSHModeCapability struct {
	Backend          string
	SandboxAvailable bool
	Available        bool
	Reason           *string
}

type ACPIntent struct {
	RequestID RequestID
	Binding   ReviewerRequestBinding
	Bridge    JSONDocument
}

// ACPLaunchWitness is emitted after the native process starts. LaunchID is
// supplied by acpx, independently of the host-observed PID/birth identity.
// It must not be inferred from the pre-launch bridge document or synthesized.
type ACPLaunchWitness struct {
	LaunchID string
	Process  ProcessGroup
}

type ACPDispatch struct {
	Intent    ACPIntent
	LaunchID  string
	Process   ProcessGroup
	SessionID *string
	RecordID  string
	Native    JSONDocument
}

type ACPReceipt struct {
	Dispatch ACPDispatch
	Accepted bool
	State    EffectState
	Receipt  JSONDocument
}

type ACPJournal interface {
	BeginACP(context.Context, ACPIntent) error
	RecordACPLaunch(context.Context, ACPIntent, ACPLaunchWitness) error
	AuthorizeACPDispatch(context.Context, ACPDispatch) error
	// Commit the launch/dispatch record first; guard the bounded ACK write
	// against STOP and stale ownership. Ambiguous writes remain unresolved.
	WithACPAck(context.Context, ACPDispatch, string, func(context.Context) error) error
	RecordACPReceipt(context.Context, ACPReceipt) error
	RecordACPCleanup(context.Context, RequestID, ProcessDisposition, bool) error
	UnsettledACP(context.Context, TaskID) (*ACPReceipt, error)
}

const ErrProviderQuota ErrorCode = "PROVIDER_QUOTA_EXHAUSTED"
const ErrProviderBindingChanged ErrorCode = "PROVIDER_BINDING_CHANGED"

// ProviderQuota is produced by the adapter from structured provider data. The
// binding is private and pins the witnessed account, provider and model.
type ProviderQuota struct {
	ResetAt time.Time
	Binding SHA256
}

type QuotaStatus struct {
	Provider       ProviderKind `json:"provider"`
	Run            RunID        `json:"run_id"`
	Evidence       EventID      `json:"event_id"`
	SourceInstance InstanceID   `json:"source_instance"`
	Code           ErrorCode    `json:"code"`
	Execution      string       `json:"execution"`
	SideEffects    string       `json:"side_effects"`
	EarliestResume *time.Time   `json:"earliest_resume_at,omitempty"`
	Authorization  string       `json:"authorization"`
	Recovery       string       `json:"recovery"`
	ResumedRun     *RunID       `json:"resumed_run_id,omitempty"`
}

type QuotaResumeFence struct {
	Run      RunID
	Evidence EventID
	Now      time.Time
}
