// Package ports defines ATO's typed boundaries. The application owns admission
// and orchestration. Storage, transport and providers implement their own side
// of these contracts.
package ports

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	LocalSchemaVersion     = 9
	ParentSchemaVersion    = 4
	PGSchemaVersion        = 9
	RuntimeHandoverVersion = 1
	EnvelopeVersion        = 1
	ObserverOnly           = "observer_only"
)

type (
	TaskID      string
	RunID       string
	RequestID   string // Durable business identifier, distinct from RequestKey.
	RequestKey  string
	CommandID   string
	NodeID      string
	ClusterID   string
	InstanceID  string
	PrincipalID string
	OwnerID     string
	RepoAlias   string
	RepoKey     string
	ProductID   string
	GitOID      string
	SHA256      string
	EventID     int64
	Revision    int64
	Generation  int64
	Attempt     int64
	Epoch       int64
)

type Scope string

const (
	ScopeRead     Scope = "read"
	ScopeControl  Scope = "control"
	ScopeHuman    Scope = "human"
	ScopeMaintain Scope = "maintain"
)

type Origin string

const (
	OriginCLI  Origin = "cli"
	OriginREST Origin = "api"
	OriginMCP  Origin = "mcp"
)

type Authority string

const (
	LocalAuthority   Authority = "local"
	ClusterAuthority Authority = "cluster"
)

// GrantsScope evaluates an operation scope for an already identified principal.
func (Authority) GrantsScope(scopes map[Scope]bool, required Scope) bool {
	return scopes[required]
}

// Caller comes from authenticated transport state. Business arguments cannot
// set these fields. Local CLI uses the trusted OS user through @local.
type Caller struct {
	Principal PrincipalID
	Origin    Origin
	Authority Authority
	// DSHSession is assigned by the MCP transport from an operator registration.
	DSHSession DSHSessionID `json:"-"`
}

type Repository struct {
	Alias RepoAlias
	Key   RepoKey
	Root  string
}

type NodeBinding struct {
	Cluster  ClusterID
	Node     NodeID
	Instance InstanceID
}

type TaskTarget struct {
	TaskID      TaskID
	ChildTaskID *TaskID // nil selects the task itself, with parent-specific routing.
}

type TaskKind string

const (
	StandaloneTask TaskKind = "standalone"
	ParentTask     TaskKind = "parent"
	ChildTask      TaskKind = "child"
	FinalTask      TaskKind = "final"
)

type TaskBinding struct {
	ID           TaskID
	Kind         TaskKind
	ParentID     *TaskID
	ChildName    string // Frozen DAG key. "__final__" is reserved.
	Repository   Repository
	Node         *NodeBinding
	LocalTaskID  *TaskID
	Owner        PrincipalID
	Generation   *Generation
	ControlEpoch *Epoch
}

// RootID identifies the parent workflow or the task itself for a root binding.
func (b TaskBinding) RootID() TaskID {
	if b.ParentID != nil {
		return *b.ParentID
	}
	return b.ID
}

func BranchName(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }
func TaskBranch(id TaskID) string  { return "ato/" + string(id) }

type RunBinding struct {
	Task       TaskBinding
	RunID      RunID
	Attempt    Attempt
	Owner      OwnerID
	OwnerEpoch *Epoch
}

// JSONDocument is validated JSON whose schema is owned by the codec or its
// producer. Preserve stored bytes where available. It is never unmarshaled
// through map[string]any for hashing or replay.
type JSONDocument = json.RawMessage

type Observation string

const (
	ObservationUnknown     Observation = "unknown"
	ObservationUnavailable Observation = "unavailable"
	ObservationUnsupported Observation = "unsupported"
	ObservationWitnessed   Observation = "witnessed"
)

type EffectState string

const (
	EffectPrepared  EffectState = "prepared"
	EffectNotIssued EffectState = "not_issued"
	EffectUnknown   EffectState = "unknown"
	EffectApplied   EffectState = "applied"
	EffectRejected  EffectState = "rejected"
)

type ErrorCode string

const (
	ErrUsage                       ErrorCode = "USAGE"
	ErrInvalidID                   ErrorCode = "INVALID_ID"
	ErrInvalidRepo                 ErrorCode = "INVALID_REPO"
	ErrInvalidJSON                 ErrorCode = "INVALID_JSON"
	ErrUnsupportedVersion          ErrorCode = "UNSUPPORTED_VERSION"
	ErrInvalidSpec                 ErrorCode = "INVALID_SPEC"
	ErrInvalidEvidence             ErrorCode = "INVALID_EVIDENCE"
	ErrUnsupportedCapability       ErrorCode = "UNSUPPORTED_CAPABILITY"
	ErrInvalidServerConfig         ErrorCode = "INVALID_SERVER_CONFIG"
	ErrBodyTooLarge                ErrorCode = "BODY_TOO_LARGE"
	ErrMethodNotAllowed            ErrorCode = "METHOD_NOT_ALLOWED"
	ErrNotFound                    ErrorCode = "NOT_FOUND"
	ErrForbidden                   ErrorCode = "FORBIDDEN"
	ErrAuthRequired                ErrorCode = "AUTH_REQUIRED"
	ErrLegacyTaskState             ErrorCode = "LEGACY_TASK_STATE"
	ErrTaskIDCollision             ErrorCode = "TASK_ID_COLLISION"
	ErrParentTaskControl           ErrorCode = "PARENT_TASK_CONTROL"
	ErrTaskControlUnsupported      ErrorCode = "TASK_CONTROL_UNSUPPORTED"
	ErrClusterTaskConfigRequired   ErrorCode = "CLUSTER_TASK_CONFIG_REQUIRED"
	ErrClusterSchemaMismatch       ErrorCode = "CLUSTER_SCHEMA_MISMATCH"
	ErrLocalSchemaMismatch         ErrorCode = "LOCAL_SCHEMA_MISMATCH"
	ErrClusterUnavailable          ErrorCode = "CLUSTER_UNAVAILABLE"
	ErrLeaseLost                   ErrorCode = "LEASE_LOST"
	ErrNodeUnavailable             ErrorCode = "NODE_UNAVAILABLE"
	ErrNodeProtocolError           ErrorCode = "NODE_PROTOCOL_ERROR"
	ErrNodeTimeout                 ErrorCode = "NODE_TIMEOUT"
	ErrNodeAuthRequired            ErrorCode = "NODE_AUTH_REQUIRED"
	ErrNodeIdentityMismatch        ErrorCode = "NODE_IDENTITY_MISMATCH"
	ErrNodeCapacity                ErrorCode = "NODE_CAPACITY"
	ErrWorktreeStorageUnavailable  ErrorCode = "WORKTREE_STORAGE_UNAVAILABLE"
	ErrBaseCommitUnavailable       ErrorCode = "BASE_COMMIT_UNAVAILABLE"
	ErrArtifactTooLarge            ErrorCode = "ARTIFACT_TOO_LARGE"
	ErrRuntimeHandoverIncompatible ErrorCode = "RUNTIME_HANDOVER_INCOMPATIBLE"
	ErrRuntimeDraining             ErrorCode = "RUNTIME_DRAINING"
	ErrExecutionUnknown            ErrorCode = "EXECUTION_UNKNOWN"
	ErrWorkerLoopDetected          ErrorCode = "WORKER_LOOP_DETECTED"
	ErrProviderTurnInterrupted     ErrorCode = "PROVIDER_TURN_INTERRUPTED"
	ErrInputDeliveryUnknown        ErrorCode = "INPUT_DELIVERY_UNKNOWN"
	ErrCodexAppUnsupported         ErrorCode = "CODEX_APP_UNSUPPORTED"
	ErrBusy                        ErrorCode = "BUSY"
	ErrNotResumable                ErrorCode = "NOT_RESUMABLE"
	ErrStopped                     ErrorCode = "STOPPED"
	ErrStaleRequest                ErrorCode = "STALE_REQUEST"
	ErrBindingChanged              ErrorCode = "BINDING_CHANGED"
	ErrDecisionConflict            ErrorCode = "DECISION_CONFLICT"
	ErrProductChanged              ErrorCode = "PRODUCT_CHANGED"
	ErrGuardrailViolation          ErrorCode = "GUARDRAIL_VIOLATION"
	ErrInputPending                ErrorCode = "INPUT_PENDING"
	ErrInputTaskCompleted          ErrorCode = "INPUT_TASK_COMPLETED"
	ErrInputRebuildRequired        ErrorCode = "INPUT_REBUILD_REQUIRED"
	ErrInputLimit                  ErrorCode = "INPUT_LIMIT"
	ErrChecksRequired              ErrorCode = "CHECKS_REQUIRED"
	ErrHostFinalizationPending     ErrorCode = "HOST_FINALIZATION_PENDING"
	ErrHostGitScopeUnsupported     ErrorCode = "HOST_GIT_SCOPE_UNSUPPORTED"
	ErrHostGitConflict             ErrorCode = "HOST_GIT_CONFLICT"
	ErrLandingRepairRequired       ErrorCode = "LANDING_REPAIR_REQUIRED"
	ErrLandingRepairBlocked        ErrorCode = "LANDING_REPAIR_BLOCKED"
	ErrHostPushFailed              ErrorCode = "HOST_PUSH_FAILED"
	ErrHostGitFailed               ErrorCode = "HOST_GIT_FAILED"
	ErrProviderExecutableMismatch  ErrorCode = "PROVIDER_EXECUTABLE_MISMATCH"
	ErrProviderProbeFailed         ErrorCode = "PROVIDER_PROBE_FAILED"
	ErrProviderProbeTimeout        ErrorCode = "PROVIDER_PROBE_TIMEOUT"
	ErrLaunchFailed                ErrorCode = "LAUNCH_FAILED"
	ErrCleanupBlocked              ErrorCode = "CLEANUP_BLOCKED"
	ErrACPXDeliveryUnknown         ErrorCode = "ACPX_DELIVERY_UNKNOWN"
	ErrRequestConflict             ErrorCode = "IDEMPOTENCY_CONFLICT"
	ErrRequestUnresolved           ErrorCode = "REQUEST_UNRESOLVED"
	ErrStateCorrupt                ErrorCode = "STATE_CORRUPT"
	ErrInternal                    ErrorCode = "INTERNAL_ERROR"
)

// APIError is carried by ordinary error returns. The codec owns the complete
// code registry and mapping from safe messages to CLI/HTTP/MCP. Do not serialize
// causes or expose a task ID through a permission error.
type APIError struct {
	Code     ErrorCode        `json:"code"`
	Message  string           `json:"message"`
	TaskID   *TaskID          `json:"task_id"`
	Conflict *LandingConflict `json:"conflict,omitempty"`
}

func (e *APIError) Error() string { return string(e.Code) + ": " + e.Message }

type Envelope[T any] struct {
	SchemaVersion int       `json:"schema_version"`
	OK            bool      `json:"ok"`
	Data          *T        `json:"data"`
	Error         *APIError `json:"error"`
}

type FrozenSpec struct {
	Document               JSONDocument // Original normalized representation.
	Digest                 SHA256
	Repo                   Repository
	Base                   GitOID
	BaseTree               GitOID
	Contract               WorkerContract
	Reviewer               *ReviewerConfig
	Guardrails             Guardrails
	CheckFiles             *FrozenCheckFiles
	SharedEnvironmentLinks []string
}

// PushEnabled also reads the normalized document when a stored task was
// reconstructed by a reader that only knows the original worker fields.
func (s FrozenSpec) PushEnabled() bool {
	if !s.Contract.CommitOnCompletion {
		return false
	}
	if s.Contract.PushOnCompletion {
		return true
	}
	var doc struct {
		Worker struct {
			Push bool `json:"push_on_completion"`
		} `json:"worker_contract"`
	}
	return json.Unmarshal(s.Document, &doc) == nil && doc.Worker.Push
}

type WorkerContract struct {
	ExpectedWritePaths *[]string `json:"expected_write_paths,omitempty"`
	ExpectedReadPaths  *[]string `json:"expected_read_paths,omitempty"`

	Objective          string
	Scope              string
	Authorization      string
	Agent              AgentSelection
	LegacyModel        *string
	QuotaRecovery      bool
	Sandbox            SandboxPolicy
	ValidationScope    ValidationScope // Empty when omitted from the frozen spec.
	VerificationPolicy VerificationPolicy
	Acceptance         []Criterion
	CommitOnCompletion bool
	PushOnCompletion   bool
	MaxAttempts        int
	MaxNoProgress      *int
}

type ValidationScope string

const (
	ValidationFocused ValidationScope = "focused"
	ValidationFull    ValidationScope = "full"
)

type CriterionKind string

const (
	CommandCriterion CriterionKind = "command"
	ManualCriterion  CriterionKind = "manual"
)

type Criterion struct {
	ID               string
	Kind             CriterionKind
	Description      string
	CoversParent     []string   `json:"covers_parent,omitempty"`
	ContractSource   string     `json:"source,omitempty"`
	FinalOnly        bool       `json:"final_only,omitempty"` // Explicit final-stage evidence intent for a parent criterion.
	Checks           [][]string // Ordered argv, with cwd chosen by host.
	Precheck         bool       `json:"precheck,omitempty"`
	RequiresLoopback bool       `json:"requires_loopback,omitempty"`
}

type AgentSelection struct {
	Kind      ProviderKind
	Model     *string
	Effort    *string
	Transport WorkerTransport
}

type Guardrails struct {
	ProtectedPaths    []string
	ForbidDeletePaths []string
}

type ReviewerConfig struct {
	Agent              AgentSelection
	AllowedKinds       []ProviderKind
	SessionMode        string
	MaxRounds          int
	AutoReworkLimit    int
	Checklist          []string
	DesignDocs         []FrozenDesignDoc
	Members            []ReviewMemberConfig
	CrossReview        bool
	AssessmentRequired bool
	Document           JSONDocument // Normalized config for historical matching.
	Digest             SHA256
}

// ReviewDepthDecision describes the risk-tiered reasoning depth chosen for a
// review turn based on changed paths, diff volume, and provider capabilities.
type ReviewDepthDecision struct {
	Tier           string   `json:"tier"`
	Effort         string   `json:"effort,omitempty"`
	Reasons        []string `json:"reasons,omitempty"`
	SensitivePaths []string `json:"sensitive_paths,omitempty"`
	Overridden     bool     `json:"overridden,omitempty"`
}

type ReviewMemberConfig struct {
	ID           string
	Agent        AgentSelection
	AllowedKinds []ProviderKind
	SessionMode  string
	Checklist    []string
	ConfigSHA    SHA256
}

type FrozenDesignDoc struct {
	Path   string
	Digest SHA256
}

type InputPage struct {
	Cursor *int64
	Limit  *int
}

type Page[T any] struct {
	Items       []T
	NextCursor  *int64
	HasMore     bool
	InboxTotal  *int64             `json:",omitempty"`
	InboxTask   *TaskID            `json:",omitempty"`
	Unavailable []InboxUnavailable `json:",omitempty"`
}

type InboxUnavailable struct {
	Task TaskID    `json:"task_id"`
	Node NodeID    `json:"execution_node_id"`
	Code ErrorCode `json:"error"`
}

type EventRef struct {
	SourceInstance InstanceID
	TaskID         TaskID
	RunID          *RunID
	ID             EventID
}

type Event struct {
	Ref        EventRef
	Kind       string
	OccurredAt time.Time
	Detail     JSONDocument
}

// BoardLimit applies the shared execution board page limit.
func BoardLimit(limit int) int {
	if limit == 0 {
		return ExecutionBoardDefaultLimit
	}
	return min(limit, ExecutionBoardMaxLimit)
}
