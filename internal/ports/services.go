package ports

import (
	"context"
	"time"
)

// CoreService is the application boundary for task admission, execution,
// verification, parent DAG control, and acceptance.
type CoreService interface {
	TaskCommands
	TaskQueries
}

// ProjectWorkbenchService owns issue, team, draft, and task-surface
// coordination. It does not own Core task lifecycle state.
type ProjectWorkbenchService interface {
	Comment(context.Context, Caller, IssueMutation, IssueComment) (IssueEvent, error)
	Attachment(context.Context, Caller, IssueID, string) (Attachment, error)
	RelateIssue(context.Context, Caller, IssueMutation, IssueID) (IssueEvent, error)
	SaveView(context.Context, Caller, RequestKey, SavedIssueView) (SavedIssueView, error)
	Views(context.Context, Caller, ProjectID, string, int) (ProjectPage[SavedIssueView], error)
	Snooze(context.Context, Caller, RequestKey, IssueID, time.Time) (time.Time, error)
	SnoozedUntil(context.Context, Caller, IssueID) (*time.Time, error)
	AuthorizeIssueAction(context.Context, Caller, IssueID, TaskTarget, Operation) error
	InboxIssue(context.Context, Caller, IssueID) (Issue, ProjectRole, bool, error)
	IssueTaskContext(context.Context, Caller, IssueID, TaskTarget, Operation) (context.Context, error)
	SubscribedIssueTimeline(context.Context, Caller, IssueID, string, int) (ProjectPage[IssueEvent], error)
	BeginIssueEffect(context.Context, Caller, RequestKey, IssueEffectRequest) (RequestKey, *IssueTaskEffect, error)
	FinishIssueEffect(context.Context, Caller, RequestKey, IssueEffectRequest, IssueTaskEffect) error
	IssueSubscription(context.Context, Caller, IssueID) (IssueSubscription, error)
	SetIssueSubscription(context.Context, Caller, IssueID, RequestKey, bool) (IssueSubscription, error)

	SaveTeamResource(context.Context, Caller, RequestKey, TeamResource) (TeamResource, error)
	TeamResources(context.Context, Caller, ProjectID, TeamKind, *TeamRef) ([]TeamResource, error)
	PreviewTeamAgent(context.Context, Caller, ProjectID, TeamRef, RepoAlias) (TeamPreview, error)
	ReadIssueWorkflow(context.Context, Caller, IssueID) (*IssueWorkflow, error)
	IssueTeamAction(context.Context, Caller, IssueTeamAction) (IssueWorkflow, error)
	IssueTeamEvidence(context.Context, Caller, IssueID, TeamTaskTarget) (TeamTaskFacts, error)
	IssueRepairForInbox(context.Context, Caller, IssueID) (*IssueRepair, bool, error)

	IssueDispatchDetail(context.Context, Caller, IssueID, DispatchID) (IssueDispatchDetail, error)
	IssueWorkerAgent(context.Context, Caller, IssueID, TaskID, string) (*TeamRef, error)
	TaskDeliveryFacts(context.Context, Caller, TaskID) (TaskDeliveryFacts, error)

	Drafts(context.Context, Caller, string, int) (ProjectPage[Draft], error)
	SaveDraft(context.Context, Caller, RequestKey, Draft) (Draft, error)
	PublishDraft(context.Context, Caller, RequestKey, string, Revision, []string, bool) (PublishDraftResult, error)
	Templates(context.Context, Caller, ProjectID, string, int) (ProjectPage[IssueTemplate], error)
	SaveTemplate(context.Context, Caller, RequestKey, IssueTemplate) (IssueTemplate, error)
	ProjectForInsights(context.Context, Caller, ProjectID) (Project, error)
}

// ProjectAutomationService owns external trigger and delivery orchestration.
// It is optional and may be absent while Core remains fully available.
type ProjectAutomationService interface {
	CurrentTriggerSource(ProjectID, string, string) SHA256
	PutTriggerRule(context.Context, Caller, TriggerAdminRequest, SHA256) (TriggerRule, error)
	GetTriggerRule(context.Context, Caller, ProjectID, string, int64) (TriggerRule, error)
	TriggerRules(context.Context, Caller, ProjectID, string) (ProjectPage[TriggerRule], error)
	TriggerReceipts(context.Context, Caller, ProjectID, string) ([]TriggerReceipt, error)
	FireTrigger(context.Context, Caller, ProjectID, string, TriggerDelivery) (TriggerReceipt, error)
	ReconcileTrigger(context.Context, Caller, ProjectID, string, RequestKey) (TriggerReceipt, error)
	WakeupInbox(context.Context, Caller) ([]TriggerReceipt, error)
	BindVCS(context.Context, Caller, RequestKey, VCSSubject, int64) (VCSReceipt, error)
	CreateVCS(context.Context, Caller, VCSWriteRequest) (VCSReceipt, error)
	ReconcileVCS(context.Context, Caller, RequestKey) (VCSReceipt, error)
	RefreshVCS(context.Context, Caller, RequestKey) (VCSReceipt, error)
	IssueVCS(context.Context, Caller, IssueID) ([]VCSReceipt, error)
	TaskVCS(context.Context, Caller, TaskID) ([]VCSReceipt, error)
	SettleHistoricalVCS(context.Context, Caller, RequestKey, RequestKey, ExternalDelivery) (VCSReceipt, error)
	RecordIssueDelivery(context.Context, Caller, IssueMutation, TaskID, ExternalDelivery) (IssueEvent, error)
}

// ProjectDispatchService owns the background settlement loop for queued
// project dispatches. It is separate from request-facing project commands.
type ProjectDispatchService interface {
	ReadyProjectDispatches(context.Context, int) ([]DispatchID, error)
	DispatchProjectIntent(context.Context, DispatchID) (DispatchReceipt, error)
}

// ProjectProvisioningService contains trusted local project bootstrap hooks.
// Request transports do not need this capability.
type ProjectProvisioningService interface {
	DefaultLocalProject(context.Context, Caller, []RepoAlias) (Project, error)
}

// ProjectIdentityService resolves an authenticated external identity to a
// project caller at the transport boundary.
type ProjectIdentityService interface {
	ResolvePrincipal(context.Context, VerifiedIdentity, Origin) (Caller, error)
}

// ExecutionBoardService is an optional read model over Core task state.
type ExecutionBoardService interface {
	Page(context.Context, Caller, ExecutionBoardQuery) (ExecutionBoardPage, error)
	Group(context.Context, Caller, TaskID) (ExecutionBoardGroup, error)
}

// BoardNotificationService is an optional delivery surface. Its store and
// routing policy remain owned by the control plane implementation.
type BoardNotificationService interface {
	Subscribe(context.Context, Caller, RequestKey, NotificationRoute) (NotificationRoute, error)
	Revoke(context.Context, Caller, string) error
	Routes(context.Context, Caller, NotificationChannel, string) (NotificationRoutePage, error)
	Pending(context.Context, Caller, string) ([]BoardNotice, error)
	Receipts(context.Context, Caller, string, BoardNoticeState, string) (BoardNoticeReceiptPage, error)
	Receipt(context.Context, Caller, string, string) (BoardNotice, error)
	Begin(context.Context, Caller, NotificationChannel, string, string) (BoardNotice, error)
	VerifyFeishuAttempt(context.Context, Caller, string, string, string) (BoardNotice, error)
	Confirm(context.Context, Caller, NotificationChannel, string, string, string, string) (BoardNotice, error)
	Intervention(context.Context, Caller, ExecutionCard) (*InterventionNotice, error)
}

// BoardNotificationConfigurator lets transport inject request-scoped policy
// without depending on the concrete notification service.
type BoardNotificationConfigurator interface {
	ConfigureBoard(ExecutionBoardService, func(context.Context) bool) BoardNotificationService
}
