package ports

import (
	"context"
	"strings"
	"time"
)

const (
	HostCheckHandoffVersion = 1

	CapabilityOfferHostCheck   CapabilityName = "offer_host_check"
	CapabilityExecuteHostCheck CapabilityName = "execute_host_check"
	CapabilityImportHostCheck  CapabilityName = "import_host_check"
	CapabilityResumeHostCheck  CapabilityName = "resume_host_check"

	ErrHostCheckHandoffPending    ErrorCode = "HOST_CHECK_HANDOFF_PENDING"
	ErrHostCheckCapabilityMissing ErrorCode = "HOST_CHECK_CAPABILITY_MISSING"
)

// HostCheckActor is supplied by the authenticated execution or authority
// adapter. Capabilities describe the caller's current grants.
type HostCheckActor struct {
	Identity     HostCheckIdentity
	Capabilities []CapabilityName
}

type HostCheckIdentity struct {
	Principal PrincipalID `json:"principal"`
	Role      ProcessRole `json:"role"`
	Node      NodeBinding `json:"node"`
}

type HostCheckRequirement struct {
	Capability CapabilityName    `json:"capability"`
	Executor   HostCheckIdentity `json:"executor"`
}

// HostCheckCandidate identifies the source before independent checks create
// a verified Product. A dirty checkout needs a patch or source digest.
type HostCheckCandidate struct {
	Base      GitOID `json:"base"`
	Head      GitOID `json:"head,omitempty"`
	Tree      GitOID `json:"tree,omitempty"`
	PatchSHA  SHA256 `json:"patch_sha256,omitempty"`
	SourceSHA SHA256 `json:"source_sha256,omitempty"`
	IndexSHA  SHA256 `json:"index_sha256,omitempty"`
}

type HostCheckCommand struct {
	Criterion  string   `json:"criterion_id"`
	Argv       []string `json:"argv"`
	Cases      []string `json:"required_cases,omitempty"`
	Assertions []string `json:"required_assertions,omitempty"`
	Artifacts  []string `json:"required_artifacts,omitempty"`
}

type HostCheckEnvironment struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Toolchain SHA256 `json:"toolchain_sha256"`
}

// HostCheckPlan freezes the delegation. Dispatch names the applied worker
// dispatch on the original run. Commands are drawn from the frozen spec.
type HostCheckPlan struct {
	Version       int                   `json:"version"`
	Key           RequestKey            `json:"key"`
	Dispatch      EventRef              `json:"worker_dispatch"`
	Attempt       Attempt               `json:"attempt"`
	Generation    *Generation           `json:"generation,omitempty"`
	ControlEpoch  *Epoch                `json:"control_epoch,omitempty"`
	Spec          SHA256                `json:"spec_sha256"`
	InputRevision Revision              `json:"input_revision"`
	InputSHA      SHA256                `json:"input_sha256"`
	Candidate     HostCheckCandidate    `json:"candidate"`
	WorkerProbe   HostCheckProbe        `json:"worker_probe"`
	HostProbe     *HostCheckProbe       `json:"host_probe,omitempty"`
	Environment   *HostCheckEnvironment `json:"required_environment,omitempty"`
	Commands      []HostCheckCommand    `json:"commands"`
	Offer         HostCheckRequirement  `json:"offer"`
	Execute       HostCheckRequirement  `json:"execute"`
	Import        HostCheckRequirement  `json:"import"`
	Resume        HostCheckRequirement  `json:"resume"`
}

type HostCheckHandoffOpen struct {
	Run              RunBinding
	ExpectedRevision Revision
	Plan             HostCheckPlan
	Notify           *Notification
}

type HostCheckHandoffRef struct {
	Task TaskID  `json:"task_id"`
	Open EventID `json:"open_event_id"`
}

type HostCheckProbe struct {
	At     time.Time   `json:"at"`
	Digest SHA256      `json:"sha256"`
	State  Observation `json:"state"`
	Reason ErrorCode   `json:"reason,omitempty"`
}

type HostCheckClaim struct {
	Key     RequestKey     `json:"key"`
	PlanSHA SHA256         `json:"plan_sha256"`
	Probe   HostCheckProbe `json:"probe"`
	TTL     time.Duration  `json:"ttl_ns"`
	// Replaces explicitly acknowledges an expired prior execution. Its
	// outcome must be reconciled before permitting another execution.
	Replaces    EventID `json:"replaces,omitempty"`
	RecoverySHA SHA256  `json:"recovery_sha256,omitempty"`
}

type HostCheckLease struct {
	Event     EventRef          `json:"event"`
	Claim     HostCheckClaim    `json:"claim"`
	Executor  HostCheckIdentity `json:"executor"`
	ClaimedAt time.Time         `json:"claimed_at"`
	ExpiresAt time.Time         `json:"expires_at"`
}

type HostCheckResult string

const (
	HostCheckPassed  HostCheckResult = "passed"
	HostCheckFailed  HostCheckResult = "failed"
	HostCheckSkipped HostCheckResult = "skipped"
)

type HostCheckFinding struct {
	ID     string          `json:"id"`
	Result HostCheckResult `json:"result"`
}

// HostCheckObjectRef is an opaque identifier at its source node. A reader
// uses the task's authority and a resource grant to fetch bytes and verify
// the digest. A reference conveys no grant.
type HostCheckObjectRef struct {
	ID     string      `json:"id"`
	Node   NodeBinding `json:"node"`
	SHA256 SHA256      `json:"sha256"`
}

type HostCheckCommandResult struct {
	Code       ErrorCode            `json:"code,omitempty"`
	Excerpt    string               `json:"excerpt,omitempty"`
	Result     HostCheckResult      `json:"result"`
	ExitCode   *int                 `json:"exit_code,omitempty"`
	BuildArgs  [][]string           `json:"build_args,omitempty"`
	Artifacts  []HostCheckObjectRef `json:"artifacts,omitempty"`
	Logs       []HostCheckObjectRef `json:"logs,omitempty"`
	Cases      []HostCheckFinding   `json:"cases,omitempty"`
	Assertions []HostCheckFinding   `json:"assertions,omitempty"`
}

// HostCheckReport pairs results positionally with the frozen commands.
type HostCheckReport struct {
	Key           RequestKey               `json:"key"`
	Lease         EventID                  `json:"lease_event_id"`
	PlanSHA       SHA256                   `json:"plan_sha256"`
	Candidate     HostCheckCandidate       `json:"observed_candidate"`
	Environment   *HostCheckEnvironment    `json:"observed_environment,omitempty"`
	InputRevision *Revision                `json:"input_revision,omitempty"`
	InputSHA      SHA256                   `json:"input_sha256,omitempty"`
	Equivalence   *HostCheckEquivalence    `json:"equivalence,omitempty"`
	StartedAt     time.Time                `json:"started_at"`
	FinishedAt    time.Time                `json:"finished_at"`
	Commands      []HostCheckCommandResult `json:"commands"`
}

// HostCheckEquivalence attests that the authorized checker verified the planned
// commit separately. Each entry lists its artifacts for the corresponding argv.
type HostCheckEquivalence struct {
	Planned   HostCheckCandidate     `json:"planned_candidate"`
	Artifacts [][]HostCheckObjectRef `json:"planned_artifacts"`
}

type HostCheckReceipt struct {
	Event    EventRef          `json:"event"`
	Digest   SHA256            `json:"sha256"`
	Executor HostCheckIdentity `json:"executor"`
	Report   HostCheckReport   `json:"report"`
}

type HostCheckImport struct {
	Key             RequestKey
	Receipt         EventID
	Digest          SHA256
	ObjectsVerified bool
}

type HostCheckInput struct {
	Event           EventRef          `json:"event"`
	Key             RequestKey        `json:"key"`
	Receipt         EventID           `json:"receipt_event_id"`
	Digest          SHA256            `json:"receipt_sha256"`
	InputID         string            `json:"input_id"`
	Revision        Revision          `json:"input_revision"`
	Actor           HostCheckIdentity `json:"actor"`
	ObjectsVerified bool              `json:"objects_verified,omitempty"`
}

type HostCheckContinuation struct {
	Event      EventRef             `json:"event"`
	Key        RequestKey           `json:"key"`
	Input      EventID              `json:"input_event_id"`
	Run        RunID                `json:"run_id"`
	Actor      HostCheckIdentity    `json:"actor"`
	Assessment *HostCheckAssessment `json:"assessment,omitempty"`
}

type HostCheckResume struct {
	Key       RequestKey
	Input     EventID
	Candidate HostCheckCandidate
	Reconcile bool `json:",omitempty"`
}

type HostCheckAssessment struct {
	Expected         HostCheckCandidate `json:"expected_candidate"`
	Tested           HostCheckCandidate `json:"tested_candidate"`
	Observed         HostCheckCandidate `json:"observed_candidate"`
	Applicable       bool               `json:"applicable"`
	Rerun            []string           `json:"rerun_criteria,omitempty"`
	FailedCases      []string           `json:"failed_cases,omitempty"`
	FailedAssertions []string           `json:"failed_assertions,omitempty"`
}

type HostCheckGuidance struct {
	State       HostCheckHandoffState `json:"state"`
	Open        EventID               `json:"open_event_id"`
	OriginRun   *RunID                `json:"origin_run_id,omitempty"`
	Phase       string                `json:"phase,omitempty"`
	Assignee    *NodeBinding          `json:"assigned_node,omitempty"`
	LeaseUntil  *time.Time            `json:"lease_expires_at,omitempty"`
	Progress    string                `json:"last_progress,omitempty"`
	ProgressAt  *time.Time            `json:"last_progress_at,omitempty"`
	WorkerProbe *HostCheckProbe       `json:"worker_probe,omitempty"`
	HostNode    *NodeBinding          `json:"receipt_node,omitempty"`
	HostResult  string                `json:"host_result,omitempty"`
	Failed      []string              `json:"failed_criteria,omitempty"`
	Receipt     EventID               `json:"receipt_event_id,omitempty"`
	Input       *Revision             `json:"input_revision,omitempty"`
	Covered     bool                  `json:"input_covered"`
	Run         *RunID                `json:"continuation_run_id,omitempty"`
	Owner       ProcessRole           `json:"responsible"`
	Missing     []string              `json:"missing,omitempty"`
	Next        string                `json:"next_step"`
	Checks      *HostCheckAssessment  `json:"checks,omitempty"`
	Environment Observation           `json:"environment_readiness"`
}

func (g HostCheckGuidance) Description() string {
	phase := g.Phase
	if phase == "" {
		phase = string(g.State)
	}
	parts := []string{phase}
	if g.Owner != "" {
		parts = append(parts, "Responsible: "+string(g.Owner))
	}
	if g.Assignee != nil {
		node := string(g.Assignee.Node)
		if node == "" {
			node = string(g.Assignee.Instance)
		}
		parts = append(parts, "Assigned node: "+node)
	}
	if g.Progress != "" {
		progress := g.Progress
		if g.ProgressAt != nil {
			progress += " at " + g.ProgressAt.UTC().Format(time.RFC3339)
		}
		parts = append(parts, "Last progress: "+progress)
	}
	if len(g.Missing) > 0 {
		parts = append(parts, "Missing: "+strings.Join(g.Missing, ", "))
	}
	return strings.Join(parts, ". ") + ". " + g.Next
}

// BindsRun associates the retained evidence with its continuation, or with the
// original run before a continuation has been prepared.
func (g *HostCheckGuidance) BindsRun(run *RunID) bool {
	if g == nil || run == nil || g.Open <= 0 {
		return false
	}
	bound := g.OriginRun
	if g.Run != nil {
		bound = g.Run
	}
	return bound != nil && *bound == *run
}

// At removes a lease assignment that expired after a checkpoint was sampled.
func (g HostCheckGuidance) At(now time.Time) HostCheckGuidance {
	if g.Assignee == nil || g.LeaseUntil == nil || now.Before(*g.LeaseUntil) {
		return g
	}
	g.State, g.Phase, g.Assignee = HostHandoffExpired, "waiting_host", nil
	g.Environment = ObservationUnknown
	g.Missing = []string{"prior execution reconciliation", "authorized host receipt"}
	g.Next = "Reconcile the expired execution before the checker claims the plan again."
	return g
}

func (g HostCheckGuidance) Summary() HostCheckGuidance {
	g.Checks, g.WorkerProbe = nil, nil
	g.Failed = g.Failed[:min(len(g.Failed), 16)]
	return g
}

type HostCheckCandidateObserver interface {
	ObserveHostCheckCandidate(context.Context, Worktree) (HostCheckCandidate, error)
}

type HostCheckHandoffState string

const (
	HostHandoffUnknown   HostCheckHandoffState = "unknown"
	HostHandoffPending   HostCheckHandoffState = "pending"
	HostHandoffClaimed   HostCheckHandoffState = "claimed"
	HostHandoffExpired   HostCheckHandoffState = "lease_expired"
	HostHandoffReceived  HostCheckHandoffState = "receipt_recorded"
	HostHandoffImported  HostCheckHandoffState = "input_recorded"
	HostHandoffContinued HostCheckHandoffState = "continuation_prepared"
	HostHandoffInactive  HostCheckHandoffState = "inactive"
)

type HostCheckHandoff struct {
	State           HostCheckHandoffState  `json:"state"`
	Open            *EventRef              `json:"open,omitempty"`
	Plan            *HostCheckPlan         `json:"plan,omitempty"`
	PlanSHA         SHA256                 `json:"plan_sha256,omitempty"`
	StoredInput     *Revision              `json:"stored_input_revision,omitempty"`
	Leases          []HostCheckLease       `json:"leases,omitempty"`
	Receipt         *HostCheckReceipt      `json:"receipt,omitempty"`
	Input           *HostCheckInput        `json:"input,omitempty"`
	Continuation    *HostCheckContinuation `json:"continuation,omitempty"`
	LastEventAt     *time.Time             `json:"-"`
	LastEvent       string                 `json:"-"`
	ProcessRecorded bool                   `json:"-"`
}

// HostCheckHandoffTx lives at the original task's execution authority.
// PrepareHostCheckContinuation prepares an ordinary worker resume; launch
// remains the responsibility of the existing run launcher and reconciler.
type HostCheckHandoffTx interface {
	OpenHostCheckHandoff(context.Context, HostCheckActor, HostCheckHandoffOpen) (HostCheckHandoff, error)
	ReadHostCheckHandoff(context.Context, HostCheckHandoffRef) (HostCheckHandoff, error)
	// The bool is true on a new claim. A replay only returns the saved lease.
	ClaimHostCheckHandoff(context.Context, HostCheckActor, HostCheckHandoffRef, HostCheckClaim) (HostCheckLease, bool, error)
	RecordHostCheckReceipt(context.Context, HostCheckActor, HostCheckHandoffRef, HostCheckReport) (HostCheckReceipt, error)
	ImportHostCheckReceipt(context.Context, HostCheckActor, HostCheckHandoffRef, HostCheckImport) (HostCheckInput, error)
	PrepareHostCheckContinuation(context.Context, HostCheckActor, HostCheckHandoffRef, HostCheckResume, RunPreparation) (RunRecord, error)
}

// HostCheckPlacementTx binds the first claim to a currently authorized site.
type HostCheckPlacementTx interface {
	PlaceHostCheck(context.Context, HostCheckActor, HostCheckHandoffRef, SHA256, HostCheckIdentity, HostCheckProbe) (HostCheckHandoff, error)
}

// HostCheckSite represents a host already granted access to this task and
// repository by the execution authority. Probe must run on that host.
type HostCheckSite interface {
	CheckIdentity() HostCheckIdentity
	ProbeLoopback(context.Context) (HostCheckProbe, error)
	ExecuteHandoff(context.Context, HostCheckHandoffRef, HostCheckLease, ExecHooks) (HostCheckReport, error)
}

// HostCheckProcessTx records a local check process before dispatch. It keeps
// the original run's cleanup fence usable while that run is settled.
type HostCheckProcessTx interface {
	RecordHostCheckProcess(context.Context, HostCheckActor, HostCheckHandoffRef, EventID, ProcessIdentity, bool) error
}

// HostCheckProgress contains the handoff facts safe to show with task status.
type HostCheckProgress struct {
	State       HostCheckHandoffState `json:"state"`
	Open        EventRef              `json:"handoff"`
	Executor    HostCheckIdentity     `json:"executor"`
	WorkerProbe HostCheckProbe        `json:"worker_probe"`
	HostProbe   *HostCheckProbe       `json:"host_probe,omitempty"`
	Receipt     *EventRef             `json:"receipt,omitempty"`
	Missing     string                `json:"missing,omitempty"`
	NextStep    string                `json:"next_step,omitempty"`
}

// HostCheckInputDraft is the ordinary input produced by a verified receipt.
// The parent or standalone authority commits it against the original prefix.
type HostCheckInputDraft struct {
	Revision Revision
	Request  InputAddRequest
	Actor    PrincipalID
}
