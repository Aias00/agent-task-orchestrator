package ports

import "time"

type GitAttachment struct {
	Repository RepoAlias `json:"repo"`
	Commit     GitOID    `json:"commit"`
	Path       string    `json:"path,omitempty"`
}

type GitAttachmentSource struct {
	Repository Repository
	Cluster    ClusterID
	Node       NodeID
}

type GitAttachmentData struct {
	Text   string
	Source GitAttachmentSource
}

type Attachment struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Digest SHA256         `json:"sha256"`
	Text   string         `json:"text,omitempty"`
	Git    *GitAttachment `json:"git,omitempty"`
}

type IssueComment struct {
	Text        string        `json:"text"`
	Mentions    []PrincipalID `json:"mentions,omitempty"`
	Attachments []Attachment  `json:"attachments,omitempty"`
}

type DraftMessage struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type Draft struct {
	ID         string         `json:"id"`
	Project    ProjectID      `json:"project_id"`
	Revision   Revision       `json:"revision"`
	Title      string         `json:"title"`
	Objective  string         `json:"objective"`
	Source     string         `json:"source,omitempty"`
	Repository RepoAlias      `json:"repo,omitempty"`
	Node       *NodeID        `json:"node,omitempty"`
	Spec       JSONDocument   `json:"spec,omitempty"`
	Messages   []DraftMessage `json:"messages,omitempty"`
	Template   string         `json:"template_id,omitempty"`
	Version    Revision       `json:"template_version,omitempty"`
	Published  IssueID        `json:"published_issue,omitempty"`
}

type IssueTemplate struct {
	ID         string       `json:"id"`
	Project    ProjectID    `json:"project_id"`
	Version    Revision     `json:"version"`
	Name       string       `json:"name"`
	Objective  string       `json:"objective"`
	Repository RepoAlias    `json:"repo"`
	Node       *NodeID      `json:"node,omitempty"`
	Spec       JSONDocument `json:"spec"`
}

type SavedIssueView struct {
	ID       string      `json:"id"`
	Project  ProjectID   `json:"project_id"`
	Revision Revision    `json:"revision"`
	Name     string      `json:"name"`
	Layout   string      `json:"layout"`
	Search   string      `json:"search,omitempty"`
	Stage    IssueStage  `json:"stage,omitempty"`
	Assignee PrincipalID `json:"assignee,omitempty"`
}

type IssueInboxItem struct {
	ID       string       `json:"id"`
	Issue    IssueID      `json:"issue_id"`
	Title    string       `json:"title"`
	Kind     string       `json:"kind"`
	Root     TaskID       `json:"root_task_id,omitempty"`
	Target   TaskID       `json:"task_id,omitempty"`
	Question RequestID    `json:"question_id,omitempty"`
	Until    *time.Time   `json:"snoozed_until,omitempty"`
	Repair   *IssueRepair `json:"repair,omitempty"`
}

type WorkbenchRecord struct {
	Kind     string
	Scope    string
	ID       string
	Revision Revision
	Document JSONDocument
}

// IssueTaskEffect identifies a native action and its retained receipt. The
// issue timeline checks current task visibility before revealing the binding.
type IssueTaskEffect struct {
	Action   Operation   `json:"operation"`
	Root     TaskID      `json:"root_task_id,omitempty"`
	Task     TaskID      `json:"task_id"`
	Run      *RunID      `json:"run_id,omitempty"`
	Revision *Revision   `json:"input_revision,omitempty"`
	Command  *CommandID  `json:"command_id,omitempty"`
	Product  ProductID   `json:"product_id,omitempty"`
	State    EffectState `json:"state"`
}

type IssueSubscription struct {
	Issue  IssueID `json:"issue_id"`
	Active bool    `json:"active"`
}
