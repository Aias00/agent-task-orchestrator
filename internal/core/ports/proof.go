package ports

import (
	"context"
	"time"
)

type MaterialRef struct {
	Path   *string
	Commit *GitOID
}

type SourceRef struct {
	Version       int
	System        string
	Project       string
	Scope         string
	Locator       string
	Checksum      string
	Applicability string
	Witness       string
	ExcerptSHA256 SHA256
}

type InputAddRequest struct {
	Mutation
	Text              string
	Materials         []MaterialRef
	Withdraws         string
	Supersedes        string
	SourceRef         *SourceRef         // UP-03 versioned extension; absent in baseline requests.
	RepairSource      *RepairInputSource `json:"-"` // Internal provenance for parent graph repairs.
	HostCheckRevision *Revision          `json:"-"` // Original input prefix for an independently verified host check receipt.
	ExpectedProduct   *AcceptanceBinding `json:"-"` // Internal fence for inputs attached to a standalone repair.
}

type InputListRequest struct {
	Target TaskTarget
	Page   InputPage
}

type InputListView struct {
	TaskID         TaskID
	StoredRevision Revision
	Page[InputRecord]
}

// FinalRepairSource binds a targeted parent rework request to a specific
// final-acceptance failure criterion, check receipt, or review finding.
type FinalRepairSource struct {
	FinalRun        *RunID      `json:"final_run_id,omitempty"`
	FinalGeneration *Generation `json:"final_generation,omitempty"`
	ParentCriterion string      `json:"parent_criterion,omitempty"`
	ReceiptID       string      `json:"receipt_id,omitempty"`
	ReviewID        string      `json:"review_id,omitempty"`
	GroupID         string      `json:"group_id,omitempty"`
	FindingID       string      `json:"finding_id,omitempty"`
}

type RepairInputSource struct {
	Task       TaskID             `json:"task_id"`
	Run        RunID              `json:"run_id,omitempty"`
	Product    ProductID          `json:"product_id,omitempty"`
	Generation *Generation        `json:"generation,omitempty"`
	Final      *FinalRepairSource `json:"final,omitempty"`
}

type InputRecord struct {
	ID         string
	TaskID     TaskID
	Revision   Revision
	Actor      PrincipalID
	Origin     Origin
	Key        RequestKey
	At         time.Time
	Text       string
	Materials  []MaterialRef
	SourceRef  *SourceRef
	Repair     *RepairInputSource `json:",omitempty"`
	Withdraws  string             `json:",omitempty"`
	Supersedes string             `json:",omitempty"`
	Digest     SHA256
	Bytes      int
}

// ActiveInputs resolves the immutable amendment records in this input prefix.
func ActiveInputs(records []InputRecord) []InputRecord {
	inactive := make(map[string]bool)
	for _, r := range records {
		if r.Withdraws != "" {
			inactive[r.Withdraws] = true
		}
		if r.Supersedes != "" {
			inactive[r.Supersedes] = true
		}
	}
	active := make([]InputRecord, 0, len(records))
	for _, r := range records {
		if r.Withdraws == "" && !inactive[r.ID] {
			active = append(active, r)
		}
	}
	return active
}

type InputSnapshot struct {
	Revision Revision
	Digest   SHA256
	Records  []InputRecord
	Ref      *EventRef
}

// InputCoverage is the retained product's coverage, bound to its producing run.
type InputCoverage struct {
	Product    ProductID   `json:"product_id"`
	Run        RunID       `json:"run_id"`
	Generation *Generation `json:"generation"`
	Revision   Revision    `json:"revision"`
	At         *time.Time  `json:"recorded_at"`
}

type InputProgress struct {
	Stored         Revision
	Selected       *Revision
	Prepared       *Revision
	NativeOffered  *Revision
	NativeDelivery string
	DeliveryMode   string
	NativeAck      *Revision
	Consumed       *Revision
	Covered        *Revision
	Pending        bool
}

type ContextItem struct {
	Kind     string
	Required bool
	Included bool
	Ref      *EventRef
	Digest   *SHA256
	Reason   string
	Bytes    *int `json:"bytes,omitempty"`
}

type ContextAssembly struct {
	Version int
	Items   []ContextItem
}

// ContextManifestItem is the read-only public projection of one assembled or
// omitted material item recorded at worker dispatch.
type ContextManifestItem struct {
	Kind     string  `json:"kind"`
	Required bool    `json:"required"`
	Included bool    `json:"included"`
	EventID  EventID `json:"event_id,omitempty"`
	RunID    *RunID  `json:"run_id,omitempty"`
	Digest   *SHA256 `json:"digest,omitempty"`
	Reason   string  `json:"reason,omitempty"`
	Bytes    *int    `json:"bytes,omitempty"`
}

// ContextManifestGroups organizes manifest items into three reading groups
// without changing prompt assembly order, budget, or requiredness.
type ContextManifestGroups struct {
	ContractAndInputs []ContextManifestItem `json:"contract_and_inputs"`
	CurrentStage      []ContextManifestItem `json:"current_stage"`
	HistoricalHandoff []ContextManifestItem `json:"historical_handoff"`
}

type ContextManifestChange struct {
	Kind       string `json:"kind"`
	Change     string `json:"change"`
	FromDigest string `json:"from_digest,omitempty"`
	ToDigest   string `json:"to_digest,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type ContextManifestDiff struct {
	ComparedToAttempt Attempt                 `json:"compared_to_attempt"`
	Added             []string                `json:"added,omitempty"`
	Removed           []string                `json:"removed,omitempty"`
	Changed           []ContextManifestChange `json:"changed,omitempty"`
}

type ContextAttemptManifest struct {
	Attempt               Attempt               `json:"attempt"`
	DispatchEventID       EventID               `json:"dispatch_event_id"`
	DispatchState         string                `json:"dispatch_state"`
	DispatchReason        string                `json:"dispatch_reason,omitempty"`
	SelectedInputRevision Revision              `json:"selected_input_revision"`
	InputSHA256           SHA256                `json:"input_sha256,omitempty"`
	SpecSHA256            SHA256                `json:"spec_sha256,omitempty"`
	ContractViewSHA256    SHA256                `json:"contract_view_sha256,omitempty"`
	PromptSHA256          SHA256                `json:"prompt_sha256,omitempty"`
	KnownBytes            int                   `json:"known_bytes"`
	MissingBytesItems     []string              `json:"missing_bytes_items,omitempty"`
	Groups                ContextManifestGroups `json:"groups"`
	Diff                  *ContextManifestDiff  `json:"diff,omitempty"`
}

type ContextRejectionRecord struct {
	EventID    EventID   `json:"event_id"`
	Attempt    Attempt   `json:"attempt"`
	Code       ErrorCode `json:"code"`
	Reason     string    `json:"reason"`
	Bytes      int       `json:"bytes"`
	LimitBytes int       `json:"limit_bytes"`
}

// ContextManifestView exposes read-only context assembly manifests, byte
// accounting, over-budget rejections, and delivery stage evidence.
type ContextManifestView struct {
	TaskID         TaskID                   `json:"task_id"`
	Generation     *Generation              `json:"generation,omitempty"`
	RunID          *RunID                   `json:"run_id,omitempty"`
	LimitBytes     int                      `json:"limit_bytes"`
	Attempts       []ContextAttemptManifest `json:"attempts"`
	Rejections     []ContextRejectionRecord `json:"rejections,omitempty"`
	DeliveryStages *InputProgress           `json:"delivery_stages,omitempty"`
}

type Handoff struct {
	Version  int
	Producer string
	Subtype  string
	Status   string
	Binding  RunBinding
	Dispatch *EventRef
	Inputs   InputSnapshot
	Covered  *Revision
	Evidence []EventRef
	Facts    JSONDocument
	FactsSHA *SHA256
}

type Worktree struct {
	Task TaskBinding
	Path string
	Ref  string
	Base GitOID
	Head *GitOID
}

type DiffFile struct {
	Path    string // May carry unnormalized Git path bytes internally.
	Status  string
	Added   *int
	Deleted *int
	Binary  *bool
}

type DiffView struct {
	Attempt   *AttemptDiff `json:",omitempty"`
	Base      GitOID
	Files     []DiffFile
	Patch     []byte
	Truncated bool
	Summary   JSONDocument
}

type Product struct {
	// ProducingRun is set when verification rebinds a product to a later run.
	ProducingRun     RunID   `json:",omitempty"`
	ProducingAttempt Attempt `json:",omitempty"`
	ID               ProductID
	Run              RunBinding
	Base             GitOID
	Tree             *GitOID
	Commit           *GitOID
	Branch           string
	ChecksSHA256     SHA256
	InputRevision    *Revision
	InputSHA256      *SHA256
	RetainedCommit   *GitOID
	Document         JSONDocument
}

type ProofSource string

const (
	ProofHostCheck ProofSource = "host_check"
	ProofReviewer  ProofSource = "reviewer"
	ProofHuman     ProofSource = "human_acceptance"
)

type ProofBinding struct {
	TaskID     TaskID
	RunID      *RunID
	Attempt    *Attempt
	ProductID  *ProductID
	Base       *GitOID
	Input      *InputSnapshot
	Generation *Generation
	ConfigSHA  *SHA256
}

type ProofRef struct {
	Source    ProofSource
	Instance  InstanceID
	RowID     *int64
	Event     *EventRef
	ReceiptID string
	Binding   ProofBinding
}

// AcceptanceSource locates the material behind a criterion. It conveys no
// verification result or human decision.
type AcceptanceSource struct {
	Kind     string     `json:"kind"`
	State    string     `json:"state"`
	Task     TaskID     `json:"task_id,omitempty"`
	Spec     SHA256     `json:"spec_sha256,omitempty"`
	InputID  string     `json:"input_id,omitempty"`
	Revision *Revision  `json:"revision,omitempty"`
	Digest   SHA256     `json:"sha256,omitempty"`
	Covered  *bool      `json:"covered_by_check,omitempty"`
	Run      RunID      `json:"run_id,omitempty"`
	Event    EventID    `json:"event_id,omitempty"`
	Instance InstanceID `json:"source_instance,omitempty"`
}

type CriterionEvidence struct {
	Provenance []AcceptanceSource `json:",omitempty"`
	Criterion  Criterion
	State      string
	Reason     *string
	Source     *ProofRef
}

type CheckInvocation struct {
	Argv     []string `json:"argv"`
	ExitCode int      `json:"returncode"`
	Passed   bool     `json:"passed"`
}

type CheckDiagnostic struct {
	CommandIndex int                `json:"command_index"`
	Code         ErrorCode          `json:"code"`
	ExitCode     int                `json:"returncode"`
	FailureIDs   []string           `json:"failure_ids,omitempty"`
	OutputSHA256 SHA256             `json:"failure_output_sha256,omitempty"`
	Probe        *CheckFailureProbe `json:"diagnostic_probe,omitempty"`
}

type CheckFailureProbe struct {
	Code     ErrorCode `json:"code"`
	ExitCode *int      `json:"returncode,omitempty"`
	Result   string    `json:"result"`
}

type CheckReceipt struct {
	Proof       ProofRef
	Criterion   string
	State       string
	Invocations []CheckInvocation
	Diagnostic  *CheckDiagnostic
	// Preserve legacy diagnostic bytes, including missing fields. Typed
	// projection must not manufacture successful invocations for old rows.
	RawDiagnostic    JSONDocument
	Excerpt          string
	Superseded       bool
	Delegated        *EventRef `json:",omitempty"`
	CheckFilesSHA256 SHA256    `json:"check_files_sha256,omitempty"`
}

type CheckSet struct {
	Run                RunBinding
	Binding            ProofBinding
	Dispatch           *EventRef
	Receipts           []CheckReceipt
	Passed             bool
	Failure            *ErrorCode // Batch failure independent of individual command results.
	ExpectedInputs     InputSnapshot
	DelegatedCandidate *HostCheckCandidate
	CheckFilesSHA256   SHA256
}

type CheckRequest struct {
	Binding          RunBinding
	Worktree         Worktree
	Criteria         []Criterion
	Snapshot         *ProductID
	Inputs           InputSnapshot
	Hooks            ExecHooks
	Dispatch         *EventRef // The caller owns persistence when it opened the dispatch.
	Handoff          EventID   // Optional receipt from an applicable host-check continuation.
	CheckFilesSHA256 SHA256
}

type HostChecks interface {
	RunChecks(context.Context, CheckRequest) (CheckSet, error)
}

type ReviewReceipt struct {
	Proof      ProofRef
	Binding    ReviewerRequestBinding
	Adapter    ProviderKind
	Result     ReviewResult
	StartedAt  *time.Time
	FinishedAt *time.Time
	Tripwire   *MutationWitness
}

// ReviewBlockerDelta compares two consecutive reviews in one repair series.
type ReviewBlockerDelta struct {
	EvidenceChanged  int `json:"evidence_changed,omitempty"`
	New              int `json:"new"`
	Repeated         int `json:"repeated"`
	NoLongerReported int `json:"no_longer_reported"`
}

type MutationWitness struct {
	Before SHA256
	After  *SHA256
	State  Observation
}

type ReviewGroup struct {
	ID      int64
	Binding ReviewerRequestBinding
	Config  ReviewerConfig
	State   string
	Members []ReviewReceipt
	Verdict *ReviewVerdict
}

// ReviewSettlementWitness is collected by the host, never from reviewer
// prose. Verify the product and task revision inside the settlement fence.
type ReviewSettlementWitness struct {
	Product              Product
	ExpectedTaskRevision Revision
}

type GroupFinish struct {
	Group     ReviewGroup
	AbortCode *ErrorCode
	MemberID  *string
	Result    *ReviewResult
	// Required for a successful cross-review aggregate; abort remains
	// possible without a new product witness and grants no approval.
	Witness *ReviewSettlementWitness
}

type VerificationTx interface {
	OpenCheckDispatch(context.Context, CheckRequest) (EventRef, error)
	SaveChecks(context.Context, CheckSet) error
	SaveReview(context.Context, ReviewReceipt) (ProofRef, error)
	BeginReviewGroup(context.Context, ReviewGroup) (ReviewGroup, error)
	StartReviewMember(context.Context, ReviewerRequestBinding) error
	SaveReviewMember(context.Context, ReviewReceipt) error
	FinishReviewGroup(context.Context, GroupFinish) (ReviewGroup, error)
}

// VerificationExitTx closes an interrupted dispatch without granting approval.
// The store verifies process exit against the original dispatch and owner.
type VerificationExitTx interface {
	PendingVerification(context.Context, RunBinding) (*EventRef, Attempt, error)
	SettleVerificationExit(context.Context, VerificationExit) error
}

type VerificationExit struct {
	Run      RunBinding
	Dispatch EventRef
	Executor ProcessIdentity
	Reason   ErrorCode
	Unissued bool // Current owner observed that the adapter was never invoked.
}

type VerificationRecheckTx interface {
	SettleRecheck(context.Context, RunOutcome, func(context.Context) error) (RunRecord, error)
}

// ReviewRepair binds the outstanding findings to the original checked cases.
// Neither is approval evidence for the new product.
type ReviewRepair struct {
	Findings    []Finding
	FirstChecks []string
}

type ProofReader interface {
	ReworkReview(context.Context, TaskID, RunID, ProductID, SHA256, int64) (ReviewRepair, error)
	CurrentChecks(context.Context, TaskID, *RunID) ([]CheckReceipt, error)
	CheckHistory(context.Context, TaskID) ([]CheckReceipt, error)
	ReadReviewGroup(context.Context, TaskID, *int64) (*ReviewGroup, error)
	ReadReviews(context.Context, TaskID, ReviewsRequest) (ReviewPage, error)
}

type ReviewPackage struct {
	Structured   bool
	RepairItems  []RepairItem
	WorkerChecks []WorkerRepairCheck
	Binding      ReviewerRequestBinding
	Worktree     Worktree
	Diff         DiffView
	Contract     FrozenSpec
	Inputs       InputSnapshot
	Checks       []CheckReceipt
	Previous     []Finding
	FrozenPlan   string
	FirstChecks  []string
	Responses    []FindingResponse
	Assembly     ContextAssembly
}

type ReviewPackages interface {
	PrepareReview(context.Context, ReviewPackage) (ReviewRequest, MutationWitness, error)
	VerifyReadOnly(context.Context, Worktree, MutationWitness) (MutationWitness, error)
}

type ArtifactReadRequest struct {
	TaskID     TaskID
	ArtifactID SHA256
	Offset     int64
}

type ArtifactManifest struct {
	ID       SHA256
	Task     TaskID
	Product  ProductID
	Base     GitOID
	Bytes    int64
	PatchSHA SHA256
	Document JSONDocument
}

type ArtifactChunk struct {
	Manifest   ArtifactManifest
	Offset     int64
	Data       []byte
	ChunkSHA   SHA256
	NextOffset *int64
}

type GitCandidate struct {
	Run      RunBinding
	Product  Product
	Ref      string
	Expected GitOID
	Tree     GitOID
	Commit   GitOID
}

// LandingPush binds a send to the exact landed commit and the original endpoint.
type LandingPush struct {
	Target string
	Head   GitOID
	Remote SHA256
}

type PublicationPush struct {
	LandingPush
	Run RunID
	ID  SHA256
}

type LandingReceipt struct {
	Target         string `json:"target_ref"`
	Head           GitOID `json:"target_commit"`
	Push           string `json:"push,omitempty"`
	NonFastForward bool   `json:"non_fast_forward,omitempty"`
	Intent         SHA256 `json:"intent,omitempty"`
}

// LandingConflict retains bounded, machine-readable evidence for a rejected
// host landing. Category values let callers choose recovery while preserving
// the legacy HOST_GIT_CONFLICT error code.
type LandingConflict struct {
	Category   string          `json:"category"`
	Paths      []string        `json:"paths,omitempty"`
	FrozenBase GitOID          `json:"frozen_base,omitempty"`
	Candidate  GitOID          `json:"candidate,omitempty"`
	TargetRef  string          `json:"target_ref,omitempty"`
	TargetHead GitOID          `json:"target_head,omitempty"`
	Receipt    *LandingReceipt `json:"landing_receipt,omitempty"`
	Recovery   string          `json:"recovery,omitempty"`
}

type GitPublication struct {
	Landing       *LandingReceipt `json:",omitempty"`
	PushPending   bool            `json:",omitempty"`
	LegacyPushRun RunID           `json:"-"`
	Candidate     GitCandidate
	State         EffectState
	RefHead       *GitOID
	Reason        *ErrorCode
	Conflict      *LandingConflict `json:"conflict,omitempty"`
}

type Worktrees interface {
	Create(context.Context, TaskBinding, FrozenSpec) (Worktree, error)
	Verify(context.Context, Worktree) (Worktree, error)
	Remove(context.Context, Worktree) error
}

type Products interface {
	Diff(context.Context, Worktree, bool) (DiffView, error)
	Snapshot(context.Context, Worktree) (Product, error)
	ReadArtifact(context.Context, ArtifactReadRequest) (ArtifactChunk, error)
	PrepareCommit(context.Context, Worktree, GitCandidate) (GitCandidate, error)
	PublishRefCAS(context.Context, GitCandidate) (GitPublication, error)
	ReconcileRef(context.Context, GitCandidate) (GitPublication, error)
}

type PublicationDelivery interface {
	PreparePublicationPush(context.Context, GitCandidate, RunID, bool) (GitPublication, *LandingPush, error)
	DeliverPublication(context.Context, GitCandidate, PublicationPush, bool) (*LandingReceipt, error)
	ObservePublicationLanding(context.Context, GitCandidate, *LandingReceipt) (GitPublication, error)
}

type FullProductDiff interface {
	FullDiff(context.Context, Worktree) (DiffView, error)
}
