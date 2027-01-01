package ports

import (
	"context"
	"time"
)

type RunKind string

const (
	RunInitial RunKind = "initial"
	RunResume  RunKind = "resume"
	RunRecheck RunKind = "recheck"
	RunHostGit RunKind = "host_finalize"
)

type RunRecord struct {
	Binding     RunBinding
	Kind        RunKind
	State       RunState
	Outcome     *string
	Reason      *ErrorCode
	Executor    *ProcessIdentity
	Child       *ProcessIdentity
	StartedAt   *time.Time
	FinishedAt  *time.Time
	Stop        bool
	Stage       JSONDocument
	Launch      *LaunchObservation  // Optional detail from the owning run ledger.
	Preparation *RunPreparationMode // Absent on runs without a recorded preparation mode.
}

type DispatchIntent struct {
	Ref             EventRef
	Run             RunBinding
	Worker          AgentSelection
	SpecSHA         SHA256
	CriteriaSHA     SHA256
	ContractViewSHA SHA256
	PromptSHA       SHA256
	Inputs          InputSnapshot
	Handoff         *EventRef
	Assembly        ContextAssembly
}

type RunPreparation struct {
	Quota                *QuotaResumeFence
	Task                 TaskBinding
	RunID                RunID
	Kind                 RunKind
	ExpectedRowRevision  Revision
	Frozen               FrozenSpec
	Worktree             *Worktree
	ChecksOnly           bool
	VerificationOnly     bool // Final runs skip worker dispatch.
	ForceHostCheckResume bool `json:",omitempty"`
	Request              *RequestIntent
	FollowupVersion      string
	LaunchToken          SHA256
}

// LaunchIntent identifies the single permitted spawn of a prepared run.
// Token references the private launch reservation. Launcher is host-observed.
type LaunchIntent struct {
	Run             RunBinding
	Spec            SHA256
	Token           SHA256
	Launcher        ProcessIdentity
	Request         *RequestIntent
	FollowupVersion string
}

type LaunchSettlement struct {
	Intent  LaunchIntent
	State   EffectState
	Process *ProcessIdentity
}

type LaunchObservation struct {
	Intent  LaunchIntent
	Receipt LaunchReceipt
	Claimed bool
}

// ReviewContinuation is a reference to prior feedback, never acceptance
// evidence for the current worktree. Receipt round numbers stay run-local.
type ReviewContinuation struct {
	RepairFailures  int       `json:"repair_failures,omitempty"`
	RepairStreak    int       `json:"repair_streak,omitempty"`
	RepairSignature string    `json:"repair_signature,omitempty"`
	FirstReviewID   int64     `json:"first_review_id,omitempty"`
	Used            int       `json:"used"`
	GrantedLimit    int       `json:"granted_limit,omitempty"`
	RunID           RunID     `json:"run_id"`
	ProductID       ProductID `json:"product_id"`
}

// ReviewRetry pins implementation evidence only. It is never a check or verdict.
type ReviewRetry struct {
	Source   RunID               `json:"source_run"`
	Product  ProductID           `json:"product_id"`
	Reviewer SHA256              `json:"reviewer"`
	Spec     SHA256              `json:"spec"`
	Revision Revision            `json:"revision"`
	Input    SHA256              `json:"input"`
	Previous ProductID           `json:"previous,omitempty"`
	Checks   []WorkerRepairCheck `json:"repair_checks,omitempty"`
}

// BudgetAdmission is a frozen host read set. Presence selects the ledger
// path even while the execution site is waiting for confirmation.
type BudgetAdmission struct {
	BudgetSnapshot
}

type RunPreparationMode struct {
	ReviewRetry  *ReviewRetry     `json:"review_retry,omitempty"`
	CommandID    CommandID        `json:"command_id,omitempty"`
	Admission    *BudgetAdmission `json:"budget_admission,omitempty"`
	RetryPending bool             `json:"-"`
	// Bound by the host after authority confirmation. Never serialized from
	// submission data, provider input, or a retry-stage document.
	RetryAuthority     *BudgetDecision     `json:"-"`
	ReviewContinuation *ReviewContinuation `json:"review_continuation,omitempty"`
	ReviewBudget       int                 `json:"review_budget,omitempty"`
	ChecksOnly         bool                `json:"checks_only"`
	VerificationOnly   bool                `json:"verification_only"`
	Generation         *Generation         `json:"generation,omitempty"`
}

const (
	RunLaunching RunState = "launching"
	RunRunning   RunState = "running"
	RunSettled   RunState = "settled"
)

type RunOutcome struct {
	ReviewQuestion   string `json:",omitempty"`
	Run              RunBinding
	ExpectedRevision Revision // Current task row revision, distinct from input revision.
	ExpectedInputs   InputSnapshot
	State            TaskState
	Reason           *ErrorCode
	NextStep         *string
	Stage            JSONDocument
	Product          *Product
	Notify           *Notification
	FinalSummary     string
	Incident         *Incident
}

type RecoveryResolution struct {
	Run                 RunBinding
	Token               SHA256
	Evidence            SHA256
	Actor               PrincipalID
	RequireCascadedStop bool
}

// RunLauncher launches an independently owned executor after durable prepare.
// A call error cannot establish that an executor was never started.
type RunLauncher interface {
	Launch(context.Context, RunPreparation) (LaunchReceipt, error)
	ReconcileLaunch(context.Context, RunPreparation) (LaunchReceipt, error)
}

type LaunchReceipt struct {
	State   EffectState
	Process *ProcessIdentity
	Reason  *ErrorCode
}

// RunExecutor.Execute receives a run-owned context. Callers use the durable
// STOP path for an admitted run, including checks and reviewers.
type RunExecutor interface {
	Execute(context.Context, RunPreparation) error
}

type ProcessIdentity struct {
	PID   int
	Birth string // Existing host-specific digest.
}

type ProcessGroup struct {
	Leader    ProcessIdentity
	PGID      int
	Witnesses []ProcessIdentity
}

type ProcessDisposition string

const (
	ProcessLive    ProcessDisposition = "live"
	ProcessAbsent  ProcessDisposition = "absent"
	ProcessExited  ProcessDisposition = "exited"
	ProcessOther   ProcessDisposition = "reused"
	ProcessUnknown ProcessDisposition = "unknown"
)

type ProcessObservation struct {
	Identity    ProcessIdentity
	Disposition ProcessDisposition
	GroupID     *int
	ParentPID   *int
	Zombie      bool
}

type SandboxMode string

const (
	SandboxReadOnly       SandboxMode = "read-only"
	SandboxWorkspaceWrite SandboxMode = "workspace-write"
)

type SandboxPolicy struct {
	Mode          SandboxMode
	NetworkAccess *bool
	WritableRoots []string
}

type ProcessRole string

const (
	ProcessExecutor ProcessRole = "executor"
	ProcessWorker   ProcessRole = "worker"
	ProcessReviewer ProcessRole = "reviewer"
	ProcessCheck    ProcessRole = "check"
	ProcessPreview  ProcessRole = "preview"
	ProcessProbe    ProcessRole = "probe"
	ProcessBridge   ProcessRole = "bridge"
)

type ExecRequest struct {
	Role           ProcessRole
	Argv           []string
	Directory      string
	Env            []string
	Stdin          []byte
	NewSession     bool
	MaxOutputBytes int64
}

type ExecHooks struct {
	// Stdout observes provider output before capture truncation. A nil chunk marks EOF.
	Stdout     func([]byte)
	Started    func(ProcessGroup) error                                       // Persist child identity before any gated dispatch.
	Dispatched func(ProcessIdentity)                                          // The gate has received its launch payload.
	Reaped     func(ctx context.Context, child ProcessIdentity, noForks bool) // Owned group swept and Wait completed.
	Activity   func()
	Stop       func(context.Context) (bool, error)
	// GoTestActivity receives structured stdout from direct host Go checks
	// that explicitly request test JSON.
	GoTestActivity func(ProcessIdentity, GoTestActivity)
}

type ProcessResult struct {
	Code      ErrorCode
	ExitCode  *int
	Stdout    []byte
	Stderr    []byte
	Truncated bool
	Cleanup   ProcessDisposition
}

// Exec is the wait-and-capture convenience for host commands and probes. Start
// exposes streams for native/ACP adapters and leaves reaping under owner control.
type Exec interface {
	Run(context.Context, ExecRequest, ExecHooks) (ProcessResult, error)
	Start(context.Context, ExecRequest, ExecHooks) (ChildProcess, error)
}

type ChildProcess interface {
	Group() ProcessGroup
	Write(context.Context, []byte) error
	CloseInput() error
	ReadStdout(context.Context, []byte) (int, error)
	ReadStderr(context.Context, []byte) (int, error)
	ProbeExit(context.Context) (ProcessDisposition, error)
	Reap(context.Context) (ProcessResult, error)
}

type ProcessInspector interface {
	Identify(context.Context, int) (ProcessIdentity, error)
	Inspect(context.Context, ProcessIdentity) (ProcessObservation, error)
	Members(context.Context, int) ([]ProcessIdentity, error) // Empty means witnessed absence. Unknown is an error.
	StopOwnedGroup(context.Context, ProcessGroup, time.Duration) (ProcessDisposition, error)
}

// ProcessGroupSnapshotter is an optional process-table prefilter for bulk
// historical lookups. Listed groups still require live membership checks.
type ProcessGroupSnapshotter interface {
	ProcessGroups(context.Context) (map[int]struct{}, error)
}

type FileLease interface {
	Release() error
}

type HostLocks interface {
	Acquire(context.Context, string, bool) (FileLease, error) // bool selects exclusive.
}

type SandboxRequest struct {
	Role           ProcessRole
	Provider       ProviderKind
	Policy         SandboxPolicy
	Worktree       string
	RuntimeDir     string
	NativeWritable []string
	// WorkerReleaseDir is a host-resolved, private managed package. Linux
	// mounts it read-only when its original path is hidden by the sandbox.
	WorkerReleaseDir string
}
type SandboxedExec struct {
	Exec    ExecRequest
	Profile *string
	Report  CapabilityDiagnostic
}
type Sandbox interface {
	Prepare(context.Context, SandboxRequest, ExecRequest) (SandboxedExec, error)
	Diagnose(context.Context, SandboxRequest) (CapabilityDiagnostic, error)
}

type RuntimeDeclaration struct {
	Role     string
	Version  string
	Schema   int
	Handover int
	Policy   string
}

type RuntimeInstance struct {
	Declaration RuntimeDeclaration
	Binding     *NodeBinding
	Process     *ProcessIdentity
	ObservedAt  *time.Time
	Current     bool
	State       Observation
}

type RuntimeRunOwner struct {
	TaskID  TaskID          `json:"task_id"`
	RunID   RunID           `json:"run_id"`
	Runtime RuntimeInstance `json:"runtime"`
}

type RuntimeReport struct {
	Runtime    RuntimeInstance
	Draining   bool
	ActiveRuns []RunRecord
	RunOwners  []RuntimeRunOwner `json:"run_owners,omitempty"`
	Unresolved []Incident
	// HistoricalUnresolved contains retained incidents attached to terminal
	// tasks. They remain part of the audit inventory but do not block handover.
	HistoricalUnresolved []Incident `json:"historical_unresolved,omitempty"`
	PendingCommands      []CommandRecord
	Observer             *ObserverReport
	Document             JSONDocument
}

type ObserverReport struct {
	StartedAt *time.Time
	Process   *ProcessIdentity
	Heartbeat *time.Time
	Current   bool
	Counts    map[NoticeState]int64
}

type Incident struct {
	Ref           EventRef
	Run           RunBinding
	Reason        ErrorCode
	State         EffectState
	RecoveryToken *SHA256
	EvidenceSHA   *SHA256
	Detail        JSONDocument
}
