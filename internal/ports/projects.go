package ports

import (
	"context"
	"time"
)

type (
	WorkspaceID string
	ProjectID   string
	IssueID     string
	DispatchID  string
)

type PrincipalKind string

const (
	HumanPrincipal   PrincipalKind = "human"
	ServicePrincipal PrincipalKind = "service"
)

// VerifiedIdentity comes from a trusted login verifier, never a request body.
type VerifiedIdentity struct {
	Issuer  string
	Subject string
}

type ProjectPrincipal struct {
	ID     PrincipalID   `json:"id"`
	Kind   PrincipalKind `json:"kind"`
	Active bool          `json:"active"`
}

type Workspace struct {
	ID    WorkspaceID `json:"id"`
	Name  string      `json:"name"`
	Owner PrincipalID `json:"owner"`
}

type Project struct {
	ID           ProjectID   `json:"id"`
	Workspace    WorkspaceID `json:"workspace_id"`
	Name         string      `json:"name"`
	Repositories []RepoAlias `json:"repositories"`
}

type ProjectRole string

const (
	ProjectAdmin  ProjectRole = "admin"
	ProjectMember ProjectRole = "member"
	ProjectGuest  ProjectRole = "guest"
)

type ProjectMembership struct {
	Project   ProjectID   `json:"project_id"`
	Principal PrincipalID `json:"principal"`
	Role      ProjectRole `json:"role"`
	Active    bool        `json:"active"`
}

type IssueStage string

const (
	IssueTriage   IssueStage = "triage"
	IssueDevelop  IssueStage = "development"
	IssueReview   IssueStage = "review"
	IssueConfirm  IssueStage = "business_confirmation"
	IssueArchived IssueStage = "archived"
)

type Issue struct {
	ID        IssueID     `json:"id"`
	Project   ProjectID   `json:"project_id"`
	Title     string      `json:"title"`
	Objective string      `json:"objective"`
	Stage     IssueStage  `json:"stage"`
	Assignee  PrincipalID `json:"assignee,omitempty"`
	Priority  string      `json:"priority,omitempty"`
	Due       string      `json:"due,omitempty"` // YYYY-MM-DD
	Labels    []string    `json:"labels"`
	Revision  Revision    `json:"revision"`
	CreatedBy PrincipalID `json:"created_by"`
}

type CreateIssue struct {
	Key       RequestKey
	Project   ProjectID
	Title     string
	Objective string
}

type IssueMutation struct {
	Issue    IssueID
	Key      RequestKey
	Expected Revision
}

type IssuePatch struct {
	Title     *string
	Objective *string
	Stage     *IssueStage
	Priority  *string
	Due       *string // A pointer to "" clears the due date.
	Labels    *[]string
}

// IssueConflict carries the current collaboration state and fields touched
// since the expected revision. It unwraps to the standard STALE_REQUEST error.
type IssueConflict struct {
	Current Issue
	Fields  []string
	Cause   *APIError
}

func (e *IssueConflict) Error() string { return e.Cause.Error() }
func (e *IssueConflict) Unwrap() error { return e.Cause }

type FindIssues struct {
	Project  ProjectID
	Search   string
	Stage    IssueStage
	Assignee PrincipalID
	Cursor   string
	Limit    int
}

type ProjectPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"` // Can be used to poll again even when HasMore is false.
	HasMore    bool   `json:"has_more"`
}

type IssueEvent struct {
<<<<<<< 650f446c44ab91d5f3888ce9699d2ff7be5d2422
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
	Issue    IssueID          `json:"issue_id"`
	Revision Revision         `json:"revision"`
	Kind     string           `json:"kind"`
	Actor    PrincipalID      `json:"actor"`
	At       time.Time        `json:"at"`
	Fields   []string         `json:"fields,omitempty"`
	From     PrincipalID      `json:"from,omitempty"`
	To       PrincipalID      `json:"to,omitempty"`
	Reason   string           `json:"reason,omitempty"`
	Comment  *IssueComment    `json:"comment,omitempty"`
	Related  IssueID          `json:"related_issue_id,omitempty"`
	Dispatch DispatchID       `json:"dispatch_id,omitempty"`
	Effect   *IssueTaskEffect `json:"task_effect,omitempty"`
=======
	Issue    IssueID        `json:"issue_id"`
	Revision Revision       `json:"revision"`
	Kind     string         `json:"kind"`
	Actor    PrincipalID    `json:"actor"`
	At       time.Time      `json:"at"`
	Fields   []string       `json:"fields,omitempty"`
	From     PrincipalID    `json:"from,omitempty"`
	To       PrincipalID    `json:"to,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	Evidence *TeamTaskFacts `json:"evidence,omitempty"`
	Repair   *IssueRepair   `json:"repair,omitempty"`
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
=======
	Issue    IssueID     `json:"issue_id"`
	Revision Revision    `json:"revision"`
	Kind     string      `json:"kind"`
	Actor    PrincipalID `json:"actor"`
	At       time.Time   `json:"at"`
	Fields   []string    `json:"fields,omitempty"`
	From     PrincipalID `json:"from,omitempty"`
	To       PrincipalID `json:"to,omitempty"`
	Reason   string      `json:"reason,omitempty"`
	VCS      *VCSFact    `json:"vcs,omitempty"`
>>>>>>> 5964a92b7dbbf621df031b67d07d5ff94d05a113
}

type ProjectAccess string

const (
	IssueRead  ProjectAccess = "read"
	IssueWrite ProjectAccess = "write"
	IssueAdmin ProjectAccess = "admin"
)

// TaskControl identifies the durable authority that owns the root task.
type TaskControl struct {
	Authority Authority `json:"authority"`
	ID        string    `json:"id"`
}

type IssueTaskLink struct {
	Issue      IssueID     `json:"issue_id"`
	Control    TaskControl `json:"control"`
	Root       TaskID      `json:"root_task_id"`
	Purpose    string      `json:"purpose"`
	Primary    bool        `json:"primary"`
	Shared     bool        `json:"shared"`
	RequestKey RequestKey  `json:"-"` // Native submit request key, when created through the outbox.
	Owner      PrincipalID `json:"-"`
	Actor      PrincipalID `json:"-"`
}

type LinkIssueTask struct {
	IssueMutation
	Root    TaskID
	Purpose string
	Primary bool
	Share   bool
}

type QueueIssueDispatch struct {
	IssueMutation
	Agents     []TeamPlacement `json:",omitempty"`
	Repository RepoAlias
	Node       *NodeID
	Spec       JSONDocument
	Purpose    string
	Share      bool
}

type DispatchState string

const (
	DispatchPending     DispatchState = "pending"
	DispatchInFlight    DispatchState = "in_flight"
	DispatchUnknown     DispatchState = "unknown"
	DispatchAccepted    DispatchState = "accepted"
	DispatchDenied      DispatchState = "denied"
	DispatchLinkBlocked DispatchState = "link_blocked"
)

type DispatchReceipt struct {
	ID      DispatchID    `json:"id"`
	Issue   IssueID       `json:"issue_id"`
	State   DispatchState `json:"state"`
	Root    TaskID        `json:"root_task_id,omitempty"`
	Failure ErrorCode     `json:"failure,omitempty"`
}

// ProjectCommands and ProjectQueries are the shared application boundary for
// transports and project-level features. Caller must come from authentication.
type ProjectCommands interface {
	CreateWorkspace(context.Context, Caller, RequestKey, string) (Workspace, error)
	CreateProject(context.Context, Caller, RequestKey, WorkspaceID, string, []RepoAlias) (Project, error)
	SetProjectMember(context.Context, Caller, RequestKey, ProjectMembership) (ProjectMembership, error)
	CreateIssue(context.Context, Caller, CreateIssue) (Issue, error)
	UpdateIssue(context.Context, Caller, IssueMutation, IssuePatch) (Issue, error)
	AssignIssue(context.Context, Caller, IssueMutation, PrincipalID, string) (Issue, error)
	ShareIssue(context.Context, Caller, IssueMutation, PrincipalID, bool) (Issue, error)
	LinkIssueTask(context.Context, Caller, LinkIssueTask) (IssueTaskLink, error)
	QueueIssueDispatch(context.Context, Caller, QueueIssueDispatch) (DispatchReceipt, error)
}

type ProjectQueries interface {
	Workspaces(context.Context, Caller) ([]Workspace, error)
	Projects(context.Context, Caller, WorkspaceID) ([]Project, error)
	ProjectMembers(context.Context, Caller, ProjectID) ([]ProjectMembership, error)
	AuthorizeIssue(context.Context, Caller, IssueID, ProjectAccess) (Issue, error)
	FindIssues(context.Context, Caller, FindIssues) (ProjectPage[Issue], error)
	IssueTimeline(context.Context, Caller, IssueID, string, int) (ProjectPage[IssueEvent], error)
	IssueTaskLinks(context.Context, Caller, IssueID) ([]IssueTaskLink, error)
	AuthorizeIssueTask(context.Context, Caller, IssueID, TaskTarget, Operation) error
	IssueDispatch(context.Context, Caller, IssueID, DispatchID) (DispatchReceipt, error)
}
