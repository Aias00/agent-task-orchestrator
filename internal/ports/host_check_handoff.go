package ports

import (
	"context"
	"time"
)

const (
	HostCheckHandoffVersion = 1

	CapabilityOfferHostCheck   CapabilityName = "offer_host_check"
	CapabilityExecuteHostCheck CapabilityName = "execute_host_check"
	CapabilityImportHostCheck  CapabilityName = "import_host_check"
	CapabilityResumeHostCheck  CapabilityName = "resume_host_check"

	ErrHostCheckHandoffPending ErrorCode = "HOST_CHECK_HANDOFF_PENDING"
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
}

type HostCheckCommand struct {
	Criterion string   `json:"criterion_id"`
	Argv      []string `json:"argv"`
}

// HostCheckPlan freezes the delegation. Dispatch names the applied worker
// dispatch on the original run. Commands are drawn from the frozen spec.
type HostCheckPlan struct {
	Version       int                  `json:"version"`
	Key           RequestKey           `json:"key"`
	Dispatch      EventRef             `json:"worker_dispatch"`
	Attempt       Attempt              `json:"attempt"`
	Generation    *Generation          `json:"generation,omitempty"`
	ControlEpoch  *Epoch               `json:"control_epoch,omitempty"`
	Spec          SHA256               `json:"spec_sha256"`
	InputRevision Revision             `json:"input_revision"`
	InputSHA      SHA256               `json:"input_sha256"`
	Candidate     HostCheckCandidate   `json:"candidate"`
	WorkerProbe   HostCheckProbe       `json:"worker_probe"`
	Commands      []HostCheckCommand   `json:"commands"`
	Offer         HostCheckRequirement `json:"offer"`
	Execute       HostCheckRequirement `json:"execute"`
	Import        HostCheckRequirement `json:"import"`
	Resume        HostCheckRequirement `json:"resume"`
}

type HostCheckHandoffOpen struct {
	Run              RunBinding
	ExpectedRevision Revision
	Plan             HostCheckPlan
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
	Key        RequestKey               `json:"key"`
	Lease      EventID                  `json:"lease_event_id"`
	PlanSHA    SHA256                   `json:"plan_sha256"`
	Candidate  HostCheckCandidate       `json:"observed_candidate"`
	StartedAt  time.Time                `json:"started_at"`
	FinishedAt time.Time                `json:"finished_at"`
	Commands   []HostCheckCommandResult `json:"commands"`
}

type HostCheckReceipt struct {
	Event    EventRef          `json:"event"`
	Digest   SHA256            `json:"sha256"`
	Executor HostCheckIdentity `json:"executor"`
	Report   HostCheckReport   `json:"report"`
}

type HostCheckImport struct {
	Key     RequestKey
	Receipt EventID
	Digest  SHA256
}

type HostCheckInput struct {
	Event    EventRef          `json:"event"`
	Key      RequestKey        `json:"key"`
	Receipt  EventID           `json:"receipt_event_id"`
	Digest   SHA256            `json:"receipt_sha256"`
	InputID  string            `json:"input_id"`
	Revision Revision          `json:"input_revision"`
	Actor    HostCheckIdentity `json:"actor"`
}

type HostCheckContinuation struct {
	Event EventRef          `json:"event"`
	Key   RequestKey        `json:"key"`
	Input EventID           `json:"input_event_id"`
	Run   RunID             `json:"run_id"`
	Actor HostCheckIdentity `json:"actor"`
}

type HostCheckResume struct {
	Key       RequestKey
	Input     EventID
	Candidate HostCheckCandidate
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
	State        HostCheckHandoffState  `json:"state"`
	Open         *EventRef              `json:"open,omitempty"`
	Plan         *HostCheckPlan         `json:"plan,omitempty"`
	PlanSHA      SHA256                 `json:"plan_sha256,omitempty"`
	StoredInput  *Revision              `json:"stored_input_revision,omitempty"`
	Leases       []HostCheckLease       `json:"leases,omitempty"`
	Receipt      *HostCheckReceipt      `json:"receipt,omitempty"`
	Input        *HostCheckInput        `json:"input,omitempty"`
	Continuation *HostCheckContinuation `json:"continuation,omitempty"`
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
