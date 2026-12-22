package ports

import (
	"context"
	"time"
)

const ProjectSchemaVersion = 5

type ProjectMode string

const (
	ProjectsActive   ProjectMode = "active"
	ProjectsDraining ProjectMode = "draining"
	ProjectsDisabled ProjectMode = "disabled"
)

// ProjectRepository executes authorization checks and mutations against one
// snapshot. Writes serialize before reading state. Dispatch writes may settle
// outstanding intents while the repository is draining.
type ProjectRepository interface {
	Control() TaskControl
	Read(context.Context, func(ProjectReadTx) error) error
	Write(context.Context, func(ProjectWriteTx) error) error
	DispatchWrite(context.Context, func(ProjectWriteTx) error) error
}

type VisibleIssue struct {
	Issue    Issue
	Role     ProjectRole
	Position int64
}

type ProjectDispatchIntent struct {
	Receipt      DispatchReceipt
	Agents       []BoundTeamAgent
	Plan         *DispatchPlan
	Continuation *ContinuationEvidence
	Caller       Caller
	Request      SubmitRequest
	Purpose      string
	Share        bool
	Trigger      *TriggerReceipt
	Issued       bool
	Attempt      int64
	LeaseUntil   time.Time
}

type ProjectReadTx interface {
	TeamResource(ProjectID, TeamKind, TeamRef) (TeamResource, error)
	TeamResources(ProjectID, TeamKind) ([]TeamResource, error)
	Workflow(IssueID) (*IssueWorkflow, error)
	Principal(PrincipalID) (ProjectPrincipal, error)
	Identity(VerifiedIdentity) (PrincipalID, error)
	Workspace(WorkspaceID) (Workspace, error)
	Workspaces(PrincipalID) ([]Workspace, error)
	Project(ProjectID) (Project, error)
	Projects(PrincipalID, WorkspaceID) ([]Project, error)
	ProjectRole(ProjectID, PrincipalID) (ProjectRole, error)
	Members(ProjectID) ([]ProjectMembership, error)
	Issue(IssueID, PrincipalID) (VisibleIssue, error)
	Issues(PrincipalID, FindIssues, int64, int) ([]VisibleIssue, error)
	Events(IssueID, int64, int) ([]PositionedIssueEvent, error)
	ChangedFields(IssueID, Revision) ([]string, error)
	Links(IssueID) ([]IssueTaskLink, error)
	PrimaryLink(TaskControl, TaskID) (IssueTaskLink, error)
	Request(PrincipalID, RequestKey, SHA256) (JSONDocument, error) // nil for a missing key
	Dispatch(DispatchID) (ProjectDispatchIntent, error)
	ReadyDispatches(int) ([]DispatchID, error)
	Resource(ProjectID, ProjectResourceID) (StoredProjectResource, error)
	Resources(ProjectID, ProjectResourceID, int) ([]StoredProjectResource, error)
	TriggerVersion(ProjectID, string, int64) (TriggerVersion, error)
	TriggerRules(ProjectID, string, int) ([]TriggerRule, error)
	TriggerRecord(RequestKey) (TriggerRecord, error)
	RecentTriggers(ProjectID, string, int) ([]TriggerReceipt, error)
	ReadyTriggers(int) ([]RequestKey, error)
	WakeupReceipts(PrincipalID, int) ([]TriggerReceipt, error)
	VCSIntent(RequestKey) (VCSIntent, error)
	VCSReceipts(IssueID, int) ([]VCSReceipt, error)
	Now() (time.Time, error)
	WorkbenchRecord(kind, scope, id string, revision Revision) (WorkbenchRecord, error)
	WorkbenchRecords(kind, scope, after string, limit int) ([]WorkbenchRecord, error)
}

type PositionedIssueEvent struct {
	Position int64
	Event    IssueEvent
}

type ProjectWriteTx interface {
	Mode() ProjectMode
	InsertTeamResource(TeamResource) error
	PutWorkflow(IssueID, IssueWorkflow) error
	ProjectReadTx
	PutPrincipal(ProjectPrincipal) error
	PutIdentity(VerifiedIdentity, PrincipalID, bool) error
	InsertWorkspace(Workspace) error
	InsertProject(Project) error
	PutMember(ProjectMembership) error
	// IssueRecord is for trusted reconciliation. User commands use Issue for ACL.
	IssueRecord(IssueID) (Issue, error)
	InsertIssue(Issue) error
	UpdateIssue(Issue, Revision) error
	PutIssueShare(IssueID, PrincipalID, bool) error
	AppendEvent(IssueEvent) error
	PutLink(IssueTaskLink) error
	SaveRequest(PrincipalID, RequestKey, SHA256, JSONDocument) error
	SaveResourceRequest(PrincipalID, RequestKey, SHA256, JSONDocument) error
	UpdateResourceRequest(PrincipalID, RequestKey, SHA256, JSONDocument) error
	SettleRequest(PrincipalID, RequestKey, SHA256, JSONDocument) error
	InsertResource(StoredProjectResource, []SnapshotEntry) error
	RevokeResource(ProjectResourceID) error
	InsertDispatch(ProjectDispatchIntent) error
	PutWorkbenchRecord(record WorkbenchRecord, previous Revision) error
	UpdateDispatch(ProjectDispatchIntent, int64) error
	InsertTriggerVersion(TriggerVersion) error
	InsertTriggerRecord(TriggerRecord) error
	UpdateTriggerRecord(TriggerRecord) error
	InsertVCSIntent(VCSIntent) error
	UpdateVCSIntent(VCSIntent) error
}

type projectEvidenceKey struct{}

type projectEvidenceContext struct {
	caller Caller
	link   IssueTaskLink
}

// WithProjectEvidence carries a verified, current issue link to the task
// authority. The authority must still check ownership and repository grants.
func WithProjectEvidence(ctx context.Context, caller Caller, link IssueTaskLink) context.Context {
	return context.WithValue(ctx, projectEvidenceKey{}, projectEvidenceContext{caller, link})
}

func ProjectEvidence(ctx context.Context, caller Caller) (IssueTaskLink, bool) {
	g, ok := ctx.Value(projectEvidenceKey{}).(projectEvidenceContext)
	return g.link, ok && caller == g.caller && g.link.Shared && g.link.Primary
}

// PermittedProjectEvidence limits delegated access to read-only task evidence.
func PermittedProjectEvidence(op Operation) bool {
	switch op {
	case OpActivity, OpStatus, OpTaskSurface, OpDiff, OpTrace, OpReviews, OpEvidence, OpArtifact, OpArtifactRead, OpBinding:
		return true
	default:
		return false
	}
}
