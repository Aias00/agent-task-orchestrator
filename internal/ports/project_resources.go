package ports

import (
	"context"
	"time"
)

type ProjectResourceID string

// ProjectResource is a public, immutable snapshot summary. Revocation affects
// future use of the recorded version.
type ProjectResource struct {
	ID         ProjectResourceID `json:"id"`
	Project    ProjectID         `json:"project_id"`
	Repository RepoAlias         `json:"repository"`
	Base       GitOID            `json:"base_commit"`
	Selected   []string          `json:"selected_paths"`
	Files      []SnapshotFile    `json:"files"`
	Digest     SHA256            `json:"sha256"`
	Nodes      []NodeID          `json:"nodes"`
	Preview    string            `json:"preview,omitempty"`
	PreviewSHA SHA256            `json:"preview_sha256,omitempty"`
	CreatedBy  PrincipalID       `json:"created_by"`
	CreatedAt  time.Time         `json:"created_at"`
	Revoked    bool              `json:"revoked"`
}

type SnapshotFile struct {
	Path    string `json:"path"`
	Digest  SHA256 `json:"sha256,omitempty"`
	Size    int    `json:"size,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
}

type SnapshotEntry struct {
	SnapshotFile
	Data []byte `json:"data,omitempty"`
}

type ResourceSnapshot struct {
	Base    GitOID
	Entries []SnapshotEntry
}

type StoredProjectResource struct {
	Summary ProjectResource
	Repo    Repository
}

type CaptureProjectResource struct {
	Project    ProjectID `json:"project_id"`
	Repository RepoAlias `json:"repo"`
	Paths      []string  `json:"paths"`
	Nodes      []NodeID  `json:"nodes"`
	Preview    string    `json:"preview,omitempty"`
}

type ResourceTarget struct {
	Project   ProjectID
	Resource  ProjectResourceID
	Task      TaskTarget
	Node      NodeID
	Placement *NodeBinding `json:",omitempty"`
}

type ResourceAction string

const (
	ResourcePrepare ResourceAction = "prepare"
	ResourceStart   ResourceAction = "start"
	ResourceStop    ResourceAction = "stop"
	ResourceCleanup ResourceAction = "cleanup"
	ResourceStatus  ResourceAction = "status"
)

type ResourceEnvironment struct {
	Resource  ProjectResourceID `json:"resource_id"`
	Task      TaskID            `json:"task_id"`
	Node      NodeID            `json:"node"`
	State     string            `json:"state"`
	Failure   ErrorCode         `json:"failure,omitempty"`
	Rejection ErrorCode         `json:"rejection,omitempty"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
}

type PreviewContent struct {
	ContentType string `json:"content_type"`
	Data        []byte `json:"data"`
}

// ProjectResourceNode implements node-local effects for one fixed placement.
// The application authorizes access before issuing any effect.
type ProjectResourceNode interface {
	Authorize(NodeID, TaskBinding) error
	Environment(context.Context, ResourceTarget, StoredProjectResource, []SnapshotEntry, ResourceAction, RequestKey) (ResourceEnvironment, error)
	Content(context.Context, ResourceTarget, StoredProjectResource, string) (PreviewContent, error)
	CleanupResource(context.Context, StoredProjectResource) error
}

type ProjectResourceReceiptLookup interface {
	EnvironmentReceipt(context.Context, ResourceTarget, StoredProjectResource, ResourceAction, RequestKey) (*ResourceEnvironment, error)
}

type LocalProjectResourceNode interface {
	ProjectResourceNode
	Declaration(NodeID, RepoAlias, string) (SHA256, error)
	Capture(context.Context, Repository, []string) (ResourceSnapshot, error)
}

type PlacedProjectResources interface {
	ProjectResourceNode
	CapturePlacement(context.Context, Caller, CaptureProjectResource) (Repository, SHA256, ResourceSnapshot, error)
	CheckPlacement(context.Context, Caller, Operation, RepoAlias, NodeID) error
	TaskPlacement(context.Context, TaskTarget, TaskBinding) (TaskBinding, error)
	ResourceNodes(context.Context, Caller, RepoAlias) ([]NodeID, error)
}

type ProjectResources interface {
	ResourceNodes(context.Context, Caller, ProjectID, RepoAlias) ([]NodeID, error)
	CaptureResource(context.Context, Caller, RequestKey, CaptureProjectResource) (ProjectResource, error)
	ProjectResources(context.Context, Caller, ProjectID, string, int) (ProjectPage[ProjectResource], error)
	RevokeResource(context.Context, Caller, RequestKey, ProjectID, ProjectResourceID) (ProjectResource, error)
	ResourceEnvironment(context.Context, Caller, RequestKey, ResourceTarget, ResourceAction) (ResourceEnvironment, error)
	PreviewContent(context.Context, Caller, ResourceTarget, string) (PreviewContent, error)
}

const (
	OpProjectResourceNodes   Operation = "project_resource_nodes"
	OpProjectResourceList    Operation = "project_resource_list"
	OpProjectResourceCapture Operation = "project_resource_capture"
	OpProjectResourceRevoke  Operation = "project_resource_revoke"
	OpProjectResourceStatus  Operation = "project_resource_status"
	OpProjectResourceAction  Operation = "project_resource_action"
	OpProjectResourceContent Operation = "project_resource_content"
)
