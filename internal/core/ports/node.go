package ports

import (
	"context"
	"time"
)

const NodeJournalVersion = 1

type TaskLease struct {
	TaskID TaskID
	Owner  OwnerID
	Epoch  Epoch
	Until  time.Time // Controller authority clock, independent of executor liveness.
}

type Placement struct {
	Node        NodeBinding
	Repo        RepoAlias
	LocalTaskID TaskID
	Reserved    bool
}

// BaseFetchObservation covers automatic base resolution in this node process.
// A successful object fetch does not imply a remote-tracking ref update.
type BaseFetchObservation struct {
	Result      string     `json:"result"`
	At          time.Time  `json:"at"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
}

func (f BaseFetchObservation) ValidAt(at time.Time) bool {
	if f.At.IsZero() || f.At.After(at) || f.LastSuccess != nil && (f.LastSuccess.IsZero() || f.LastSuccess.After(f.At)) {
		return false
	}
	switch f.Result {
	case "fetched":
		return f.LastSuccess != nil && f.LastSuccess.Equal(f.At)
	case "base_unavailable", "unverified", "remote_unconfigured", "ref_missing", "fetch_failed", "timeout", "cancelled":
		return true
	}
	return false
}

type RepositoryState struct {
	BaseFetch        *BaseFetchObservation `json:"base_fetch,omitempty"`
	Alias            RepoAlias             `json:"alias"`
	HeadCommit       GitOID                `json:"head_commit,omitempty"`
	RemoteHeadCommit GitOID                `json:"remote_head_commit,omitempty"`
	AutoFetchEnabled bool                  `json:"auto_fetch_enabled"`
	ObservedAt       time.Time             `json:"observed_at"`
	Error            ErrorCode             `json:"error,omitempty"`
}

type NodeObservation struct {
	Binding          NodeBinding
	Ready            bool
	Heartbeat        *time.Time
	ObservedAt       *time.Time
	Current          bool
	State            Observation
	Error            *ErrorCode
	Capacity         int
	Reservations     int
	Repositories     []RepoAlias
	RepositoryStates []RepositoryState `json:"repository_states,omitempty"`
	Runtime          *RuntimeInstance
	Capabilities     DoctorReport
	Board            []BoardObservation `json:",omitempty"`
}

type CommandKind string

const (
	CommandSubmit      CommandKind = "submit"
	CommandResume      CommandKind = "resume"
	CommandStop        CommandKind = "stop"
	CommandAnswer      CommandKind = "answer"
	CommandAccept      CommandKind = "accept"
	CommandRecover     CommandKind = "recover"
	CommandResolve     CommandKind = "resolve"
	CommandLand        CommandKind = "land"
	CommandRecheck     CommandKind = "recheck"
	CommandCleanup     CommandKind = "cleanup"
	CommandAsk         CommandKind = "ask"
	CommandSetReviewer CommandKind = "set_reviewer"
)

func (k CommandKind) StandaloneMaintenance() bool {
	switch k {
	case CommandLand, CommandRecheck, CommandCleanup, CommandAsk, CommandSetReviewer:
		return true
	default:
		return false
	}
}

func (k CommandKind) LaunchesStandalone() bool {
	return k == CommandSubmit || k == CommandResume || k == CommandRecheck
}

type CommandState string

const (
	CommandPending       CommandState = "pending"
	CommandUnknown       CommandState = "dispatch_unknown"
	ParentCommandUnknown CommandState = "unknown"
	CommandAcknowledged  CommandState = "acknowledged"
	CommandFailed        CommandState = "failed"
	CommandSuperseded    CommandState = "superseded"
	CommandExecuting     CommandState = "executing"
)

type CommandRecord struct {
	ID        CommandID
	TaskID    TaskID
	Sequence  int64
	Kind      CommandKind
	Principal PrincipalID
	Version   int64
	Payload   JSONDocument // Stored discriminated body, keyed by Kind.
	Digest    SHA256
	State     CommandState
	Result    JSONDocument
	CreatedAt time.Time
}

type ClusterTask struct {
	// Successor selects the fail-closed RPC family at the controller. It
	// cannot be set by a node or decoded from a caller's submission.
	Successor  bool               `json:"Successor,omitzero"`
	Lifecycle  TaskLifecycleTimes `json:"-"`
	Task       TaskBinding
	Placement  Placement
	Spec       FrozenSpec
	RawSpec    JSONDocument
	Desired    string
	Status     TaskState
	Version    int64
	Lease      *TaskLease
	Snapshot   *StatusView
	ObservedAt *time.Time
	Fault      *ErrorCode
	PublishRun *RunID
	// MigratedHistory allows the bound node to retain the original local
	// submission origin and checkout instead of recreating that task.
	MigratedHistory bool `json:",omitempty"`
}

type ClusterAdmission struct {
	// Private desktop links never enter the node command or RPC payload.
	After          TaskID       `json:"-"`
	RetryFrom      *RetrySource `json:"-"`
	BusinessOrigin string
	// A verified submission channel is controller-private. It must never be
	// serialized into a launch command, execution mirror or public receipt.
	SubmissionTarget *string `json:"-"`
	Request          RequestIntent
	Kind             CommandKind
	Task             TaskBinding
	Frozen           *ClusterTask // Only populated for a new submission.
}

type ParentControlAdmission struct {
	Request   RequestIntent
	ParentID  TaskID
	ChildName *string
	Kind      CommandKind
	Arguments JSONDocument
}

type AdmissionReceipt struct {
	Task    TaskBinding
	Command CommandRecord
	Replay  bool
	Data    JSONDocument
}

type LeaseCommand struct {
	Lease   TaskLease
	Command CommandID
	Node    NodeBinding
	Version int64
	// Prepare requests a fresh effect. Journal lookup and reconciliation
	// use the ordinary lease fence even after execution rights are revoked.
	Prepare bool `json:"prepare,omitempty"`
}

type ClusterSettlement struct {
	Lease    TaskLease
	Command  *CommandRecord
	Snapshot *StatusView
	Fault    *ErrorCode
}

type ClusterAuthorityTx interface {
	FindClusterRequest(context.Context, RequestIntent) (*AdmissionReceipt, error)
	AdmitCommand(context.Context, ClusterAdmission) (AdmissionReceipt, error)
	ClusterTask(context.Context, TaskID) (ClusterTask, error)
	ClusterTasks(context.Context, ListRequest) ([]ClusterTask, error)
	PendingCommand(context.Context, TaskID) (*CommandRecord, error)
	CommandHistory(context.Context, TaskID, InputPage) (Page[CommandRecord], error)
	ClaimTask(context.Context, OwnerID, time.Duration) (*TaskLease, error)
	RenewTask(context.Context, TaskLease, time.Duration) (TaskLease, error)
	ReleaseLease(context.Context, TaskLease) error
	FenceTask(context.Context, TaskLease, *NodeBinding) (ClusterTask, error)
	SettleCommand(context.Context, ClusterSettlement) error
	AppendClusterInput(context.Context, TaskBinding, RequestIntent, InputAddRequest) (InputRecord, error)
	ClusterInputs(context.Context, TaskID) ([]InputRecord, error)
	RecordNodeHeartbeat(context.Context, NodeObservation) error
	NodeInventory(context.Context) ([]NodeObservation, error)
	CommitClusterDrain(context.Context, RequestIntent, DrainMode) (RuntimeReport, error)
	RuntimeInventory(context.Context) (RuntimeReport, error)
}

type ParentFence struct {
	// Effect identifies the executing user command for a new member write.
	// Evidence reads, STOP and journal reconciliation never issue that write.
	Effect       CommandID `json:",omitempty"`
	ParentID     TaskID
	ChildName    string
	Owner        OwnerID
	Fence        Epoch
	ControlEpoch Epoch
	Generation   Generation
	RunID        *RunID
	ManifestSHA  *SHA256
}

type ParentCommand struct {
	ID        CommandID
	ParentID  TaskID
	Sequence  int64
	Kind      CommandKind
	Principal PrincipalID
	Target    ParentFence
	Arguments JSONDocument
	State     CommandState
	Result    JSONDocument
}

type ClusterParentTx interface {
	EnqueueParentControl(context.Context, ParentControlAdmission) (AdmissionReceipt, error)
	ParentCommandHistory(context.Context, TaskID, InputPage) (Page[ParentCommand], error)
	ClaimParent(context.Context, OwnerID, *TaskID, time.Duration) (*TaskLease, error)
	FenceParent(context.Context, ParentFence, NodeBinding) (ParentSnapshot, error)
	BeginParentCommand(context.Context, ParentFence) (*ParentCommand, error)
	SettleParentCommand(context.Context, ParentFence, ParentCommand) error
}

type NodeFence struct {
	Binding NodeBinding
	TaskID  TaskID
	Epoch   Epoch
	Version int64
}

type JournalEntry struct {
	Command       CommandRecord
	Fence         NodeFence
	LocalTaskID   TaskID
	PreviousRunID *RunID
	RunID         *RunID
	State         EffectState
	Receipt       JSONDocument
}

type NodeJournal interface {
	BindNode(context.Context, ClusterID, NodeID) (NodeBinding, error)
	LockTask(context.Context, TaskID) (FileLease, error)
	RecordFence(context.Context, NodeFence) error
	ReadCommand(context.Context, NodeFence, CommandRecord) (*JournalEntry, error)
	LastRun(context.Context, TaskID) (*RunID, error)
	ReserveCommand(context.Context, JournalEntry) (JournalEntry, error)
	RecordPrepared(context.Context, JournalEntry, RunID) error
	FinishCommand(context.Context, JournalEntry) error
}

type NodeEvidenceRequest struct {
	TaskID    TaskID
	Operation Operation
	Status    *StatusRequest
	Diff      *DiffRequest
	Trace     *TraceRequest
	Reviews   *ReviewsRequest
	Inbox     *InboxRequest
	Evidence  *EvidenceRequest
	Artifact  *ArtifactReadRequest

	Activity *ActivityBinding `json:",omitempty"`

	DecisionOccurrence string       `json:",omitempty"`
	TimelinePrincipal  PrincipalID  `json:",omitempty"`
	TimelineTask       *TaskBinding `json:"-"`
}

type NodeEvidence struct {
	Activity *MemberActivity `json:",omitempty"`
	Status   *StatusView
	Diff     *DiffView
	Trace    *TraceView
	Reviews  *ReviewPage
	Inbox    *Page[Question]
	Evidence *EvidenceView
	Artifact *ArtifactManifest
	Chunk    *ArtifactChunk

	Decision *DecisionReceipt `json:",omitempty"`
}

type BundleBinding struct {
	ParentID   TaskID
	ChildName  string
	TaskID     TaskID
	Generation Generation
	RunID      *RunID
	InputSHA   SHA256
	ProductID  *ProductID
}

type BundleManifest struct {
	ID       SHA256
	Binding  BundleBinding
	Commit   GitOID
	Tree     GitOID
	Base     GitOID
	Ref      string
	Bytes    int64
	Digest   SHA256
	Document JSONDocument
}

type BundleReadRequest struct {
	Fence    ParentFence
	Source   string // DAG member or "__integration__".
	BundleID SHA256
	Offset   int64
}

type BundleChunk struct {
	Offset     int64
	Data       []byte
	Digest     SHA256
	NextOffset *int64
}

type BundleReceiveRequest struct {
	BundleReadRequest
	Chunk BundleChunk
}

type BundleStatus struct {
	Published  bool
	NextOffset *int64
	Document   JSONDocument
}

type BundleStorage interface {
	ExportBundle(context.Context, Repository, BundleManifest) (BundleManifest, error)
	ReadBundle(context.Context, BundleManifest, int64) (BundleChunk, error)
	ReceiveBundle(context.Context, BundleManifest, BundleChunk) (BundleStatus, error)
	PublishBundle(context.Context, Repository, BundleManifest) (BundleStatus, error)
	CheckBundle(context.Context, Repository, BundleManifest, bool) (BundleStatus, error)
}

type NodeValidation struct {
	Spec    FrozenSpec
	Preview JSONDocument
}

type NodeParentValidation struct {
	Definition   ParentDefinition
	Repository   Repository
	Capabilities DoctorReport
	Board        []BoardObservation `json:",omitempty"`
	Runtime      RuntimeInstance
}

// NodeRPC implementations on both sides map typed calls to wire v2. The
// receiver loads durable authority and never treats DTOs as authority grants.
type NodeRPC interface {
	Health(context.Context, NodeBinding) (NodeObservation, error)
	Validate(context.Context, NodeBinding, SpecSource) (NodeValidation, error)
	Apply(context.Context, NodeBinding, LeaseCommand) (CommandRecord, error)
	Reconcile(context.Context, NodeBinding, TaskLease) (StatusView, error)
	Evidence(context.Context, NodeBinding, NodeEvidenceRequest) (NodeEvidence, error)
	ValidateParent(context.Context, NodeBinding, SpecSource) (NodeParentValidation, error)
	QueryChild(context.Context, NodeBinding, ParentFence) (ChildReport, error)
	ChildEvidence(context.Context, NodeBinding, ParentFence, NodeEvidenceRequest) (NodeEvidence, error)
	SubmitChild(context.Context, NodeBinding, ParentFence) (RunID, error)
	ResumeChild(context.Context, NodeBinding, ParentFence) (RunID, error)
	StopChild(context.Context, NodeBinding, ParentFence) error
	SyncChildInput(context.Context, NodeBinding, ParentFence) error
	AnswerChild(context.Context, NodeBinding, ParentFence, CommandID) (ControlReceipt, error)
	RecoverChild(context.Context, NodeBinding, ParentFence, CommandID) (ControlReceipt, error)
	IntegrateChild(context.Context, NodeBinding, ParentFence) (IntegrationManifest, error)
	ResolveChild(context.Context, NodeBinding, ParentFence, CommandID) (IntegrationManifest, error)
	ExportChild(context.Context, NodeBinding, ParentFence) (DependencyProduct, error)
	ReadBundle(context.Context, NodeBinding, BundleReadRequest) (BundleChunk, error)
	ReceiveBundle(context.Context, NodeBinding, BundleReceiveRequest) (BundleStatus, error)
	PublishBundle(context.Context, NodeBinding, BundleReadRequest) (BundleStatus, error)
	BundleStatus(context.Context, NodeBinding, BundleReadRequest) (BundleStatus, error)
}

type ClusterGitFence interface {
	BeginInputPublication(context.Context, TaskLease, RunBinding, InputSnapshot) error
	WithInputPublication(context.Context, TaskLease, RunBinding, func(context.Context) (GitPublication, error)) (GitPublication, error)
}

type ParentLeaseAuthority interface {
	AcquireParentLease(context.Context, TaskID, bool) (FileLease, error)
}

// ControllerAuthority is the durable task authority for all execution sites.
// A deployment supplies one implementation for standalone and workflow writes.
// NodeJournal records executor effects and cannot admit business tasks.
type ControllerAuthority interface {
	AdmitLand(context.Context, TaskBinding, RequestIntent) (AdmissionReceipt, error)
	ClusterAuthorityTx
	ClusterParentTx
	ParentAuthority
	ServiceHealth
}
