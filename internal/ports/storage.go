package ports

import (
	"context"
	"time"
)

type TaskRecord struct {
	Summary                  TaskSummary
	Spec                     FrozenSpec
	Revision                 Revision
	Worktree                 *Worktree
	WorktreeState            string
	Stop                     bool
	Origin                   SubmissionOrigin
	Product                  *Product
	Acceptance               *ControlReceipt
	Reviewer                 *ReviewerConfig
	HostGit                  *GitPublication
	LegacyAdvisoryCompletion bool
	// Historical provenance only; these fields never impose run deadlines.
	LegacySpecTimeoutSource  *string
	LegacyReviewerSources    map[string]string
	LegacyReviewerSourcesRaw JSONDocument
}

type TaskRows interface {
	Task(context.Context, TaskID) (TaskRecord, error)
	Tasks(context.Context, *RepoKey) ([]TaskRecord, error)
	ActiveRunID(context.Context, TaskID) (*RunID, error)
	Run(context.Context, RunID) (RunRecord, error)
	Runs(context.Context, TaskID) ([]RunRecord, error)
	Events(context.Context, TaskID, *EventID, int) ([]Event, error)
	Questions(context.Context, *TaskID, *string) ([]Question, error)
	Question(context.Context, RequestID) (Question, error)
}

type TaskCreation struct {
	Task             TaskRecord
	Run              *RunPreparation // nil for separately admitted DAG members and queued follow-ups.
	Followup         *FollowupIntent
	RetryFrom        *RetrySource
	InitialMaterials []string
	Submitter        Caller
}

type FollowupIntent struct {
	After   TaskID  `json:"after_task_id"`
	Run     RunID   `json:"run_id"`
	Version string  `json:"version"`
	Spec    SHA256  `json:"spec_sha256"`
	Repo    RepoKey `json:"repo_key"`
	Root    string  `json:"repo_root"`
}

type LocalFollowups interface {
	Followup(context.Context, TaskID, string) (*FollowupStatus, error)
	PendingFollowups(context.Context) ([]TaskID, error)
	PrepareFollowup(context.Context, TaskID, string, bool) (RunPreparation, error)
}

type RunClaim struct {
	TaskID           TaskID
	RunID            RunID
	Identity         ProcessIdentity
	LaunchToken      SHA256
	RuntimeVersion   string
	EnvironmentScope SHA256
}

type RunProgress struct {
	Run   RunBinding
	Stage JSONDocument
	Event *Event
}

type StopRequest struct {
	RequireExpectedRun bool
	TaskID             TaskID
	ExpectedRun        *RunID
	Reason             *ErrorCode
}

type LocalRunTx interface {
	CreateTask(context.Context, TaskCreation) (TaskRecord, error)
	PrepareRun(context.Context, RunPreparation) (RunRecord, error)
	MarkRunStarted(context.Context, RunClaim) error
	ClaimRun(context.Context, RunClaim) (RunRecord, error)
	RecordChild(context.Context, RunBinding, *ProcessIdentity) error
	SaveProgress(context.Context, RunProgress) error
	OpenDispatch(context.Context, DispatchIntent) (DispatchIntent, error)
	ResolveDispatch(context.Context, DispatchIntent, EffectState, *ErrorCode) error
	RequestStop(context.Context, StopRequest) (ControlReceipt, error)
	SettleStop(context.Context, StopRequest, ProcessDisposition) error
	SettleRun(context.Context, RunOutcome) (RunRecord, error)
	RecordRecovery(context.Context, RecoveryResolution) (ControlReceipt, error)
}

type LocalControlTx interface {
	OpenQuestion(context.Context, Question, *Notification) (Question, error) // Includes event/outbox atomically.
	RecordAnswer(context.Context, TaskID, AnswerRequest) (Question, error)
	RecordAcceptance(context.Context, TaskRecord, AcceptRequest) (ControlReceipt, error)
	SetReviewer(context.Context, TaskRecord, ReviewerConfig) error
	RecordRemoval(context.Context, TaskRecord, GitOID) error
	CommitDrain(context.Context, PrincipalID, DrainMode) (RuntimeReport, error)
}

// WorktreeRemovalTx commits the retained product witness before removal.
// Both callbacks run under the same worktree lease and may not reacquire it.
type WorktreeRemovalTx interface {
	RemoveAndRecord(context.Context, TaskRecord, WorktreeRemoval) error
}

type RemovalWitness struct {
	Head *GitOID
	Tree *GitOID
}

type WorktreeRemoval struct {
	Retirement *TaskRetirementConfirmation
	Validate   func(context.Context, Worktree) error
	Retain     func(context.Context, Worktree) (RemovalWitness, error)
	Remove     func(context.Context, Worktree, RemovalWitness) error
}

type ProductRetention interface {
	RetainProduct(context.Context, Worktree, ProductID, bool) (Product, error)
}

type TaskMaterialTx interface {
	AppendInput(context.Context, TaskBinding, PrincipalID, Origin, InputAddRequest) (InputRecord, error)
	StoredInputs(context.Context, TaskID) ([]InputRecord, error)
	SyncInputs(context.Context, RunBinding, []InputRecord) error
	FreezeInputs(context.Context, RunBinding) (InputSnapshot, error)
	OfferInputs(context.Context, RunBinding, InputSnapshot, ProcessRole, *string, SHA256) (EventRef, error)
}

type GitFinalizationTx interface {
	OpenPublication(context.Context, GitCandidate, InputSnapshot) (GitPublication, error)
	FinishPublication(context.Context, GitPublication, RunOutcome) error
}

// WithPublicationFence holds the same owner/STOP/input authority across the
// short local ref CAS. It may only invoke the already authorized ref update
// once. The intent is committed before entry and reconciled after loss.
type GitPublicationFence interface {
	WithPublicationFence(context.Context, GitCandidate, InputSnapshot, func(context.Context) (GitPublication, error)) (GitPublication, error)
}

// LocalPublicationTx combines the short local effect and database settlement.
// The precommitted candidate remains the reconciliation anchor on commit loss.
type LocalPublicationTx interface {
	PublishAndFinish(context.Context, GitCandidate, RunOutcome, func(context.Context) (GitPublication, error)) (GitPublication, error)
}

// PublicationPushTx claims a send under the local authority. The callback
// performs local Git work only. A previously claimed send can only be observed.
type PublicationPushTx interface {
	BeginPublicationPush(context.Context, GitCandidate, RunOutcome, func(context.Context, RunID) (GitPublication, *LandingPush, error)) (PublicationPush, bool, Revision, error)
}

type RunRequestLookup interface {
	PreparedRequestRun(context.Context, TaskBinding, RequestIntent) (RunRecord, error)
}

type RunLaunchTx interface {
	ReserveRunLaunch(context.Context, LaunchIntent) error
	SettleRunLaunch(context.Context, LaunchSettlement) (LaunchReceipt, error)
}

type NotificationSchemaMode string

const (
	NotificationUpgrade  NotificationSchemaMode = "upgrade"
	NotificationRollback NotificationSchemaMode = "rollback"
)

type LocalMaintenance interface {
	NotificationSchema(context.Context, NotificationSchemaMode) (int, error)
}

type RequestIntent struct {
	Caller    Caller
	Operation Operation
	Key       RequestKey
	Arguments JSONDocument // Authorized namespace and canonical digest input are codec-owned.
	Digest    SHA256
	TaskID    *TaskID
	Binding   *TaskBinding
}

type RequestRecord struct {
	Intent    RequestIntent
	State     EffectState
	Result    JSONDocument
	CreatedAt time.Time
	UpdatedAt time.Time
}

// RequestJournal is only local transport-requests.db. PG records request and
// command in the admission transaction. Historical hit checks use the current
// authorization. The bool from Begin is true for a newly persisted intent.
type RequestJournal interface {
	FindRequest(context.Context, RequestIntent) (*RequestRecord, error)
	BeginRequest(context.Context, RequestIntent) (RequestRecord, bool, error)
	FinishRequest(context.Context, RequestIntent, JSONDocument) (RequestRecord, error)
}

type LiveInputGrant struct {
	AuthorityEpoch *Epoch // Verified PG lease/fence epoch, distinct from the host process owner.
	Run            RunBinding
	Node           *NodeBinding
	Version        *int64
	Records        []InputRecord
}

type LiveInputTx interface {
	GrantLiveInput(context.Context, LiveInputGrant) error
	RevokeLiveInput(context.Context, RunBinding) error
	UnresolvedLiveInput(context.Context, TaskID) ([]LiveInputReceipt, error)
	AppendProviderEvent(context.Context, ProviderEvent) (EventRef, error)
	SaveUsage(context.Context, RunBinding, []UsageSample) error
}
