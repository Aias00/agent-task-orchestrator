package ports

import "time"

type TriggerRule struct {
	Project       ProjectID    `json:"project_id"`
	Publisher     PrincipalID  `json:"publisher,omitempty"`
	Executor      PrincipalID  `json:"executor,omitempty"`
	ID            string       `json:"id"`
	Version       int64        `json:"version"`
	Action        string       `json:"action"` // create, remind, resume
	Repository    RepoAlias    `json:"repository"`
	Node          *NodeID      `json:"node,omitempty"`
	Template      JSONDocument `json:"template,omitempty"` // frozen task spec
	TemplateSHA   SHA256       `json:"template_sha256,omitempty"`
	Title         string       `json:"title,omitempty"`
	Objective     string       `json:"objective,omitempty"`
	Issue         IssueID      `json:"issue_id,omitempty"`
	Root          TaskID       `json:"root_task_id,omitempty"`
	Source        string       `json:"source"` // manual, schedule, or configured webhook name
	Event         string       `json:"event,omitempty"`
	TimeZone      string       `json:"time_zone"`
	WindowSeconds int64        `json:"window_seconds,omitempty"`
	ExpiresAt     time.Time    `json:"expires_at,omitzero"`
	MergeSeconds  int64        `json:"merge_seconds,omitempty"`
	State         string       `json:"state"` // active, paused, revoked
}

type TriggerVersion struct {
	Rule      TriggerRule
	Caller    Caller
	Publisher Caller
	// Configured source identity, including the provider and trusted remote binding.
	SourceBinding SHA256
}

type TriggerDelivery struct {
	Source        string    `json:"source"`
	ID            string    `json:"delivery_id,omitempty"`
	Version       int64     `json:"version,omitempty"`
	Occurrence    time.Time `json:"occurrence_at,omitzero"`
	Event         string    `json:"event,omitempty"`
	ObservedBody  SHA256    `json:"-"` // derived from a verified webhook
	SourceBinding SHA256    `json:"-"`
	Self          bool      `json:"-"` // derived from authenticated source metadata
}

type TriggerReceipt struct {
	ID         RequestKey      `json:"id"`
	Project    ProjectID       `json:"project_id"`
	Rule       string          `json:"rule"`
	Version    int64           `json:"version"`
	Delivery   TriggerDelivery `json:"delivery"`
	State      string          `json:"state"`
	Reason     string          `json:"reason,omitempty"`
	Issue      IssueID         `json:"issue_id,omitempty"`
	Dispatch   DispatchID      `json:"dispatch_id,omitempty"`
	Root       TaskID          `json:"root_task_id,omitempty"`
	Recipient  PrincipalID     `json:"recipient,omitempty"`
	MergedInto RequestKey      `json:"merged_into,omitempty"`
	At         time.Time       `json:"at"`
}

type TriggerMergeTarget struct {
	Issue     IssueID
	Recipient PrincipalID
	Root      TaskID
}

type TriggerRecord struct {
	Receipt    TriggerReceipt
	MergeRoot  TaskID `json:",omitempty"`
	Digest     SHA256
	LeaseUntil time.Time
	Attempt    int64
	Issued     bool
	Resume     *ResumeBinding `json:",omitempty"`
}

type VCSSubject struct {
	Project ProjectID `json:"project_id"`
	Issue   IssueID   `json:"issue_id"`
	Root    TaskID    `json:"root_task_id"`
	Child   *TaskID   `json:"child_task_id,omitempty"`
	Remote  string    `json:"remote"`
	Head    string    `json:"head"`
	Commit  GitOID    `json:"commit"`
	Base    string    `json:"base"`
}

type VCSCheck struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Conclusion string `json:"conclusion,omitempty"`
}

type VCSFact struct {
	Provider    string     `json:"provider"`
	Repository  string     `json:"repository"`
	Number      int64      `json:"number"`
	URL         string     `json:"url"`
	State       string     `json:"state"` // open, closed, merged
	Head        string     `json:"head"`
	Commit      GitOID     `json:"commit"`
	Base        string     `json:"base"`
	MergeCommit GitOID     `json:"merge_commit,omitempty"`
	MergedAt    *time.Time `json:"merged_at,omitempty"`
	CI          []VCSCheck `json:"ci,omitempty"`
	CIState     string     `json:"ci_state"` // observed or unknown
	ObservedAt  time.Time  `json:"observed_at"`
}

type ExternalDelivery struct {
	URL   string `json:"url,omitempty"`
	Error string `json:"error,omitempty"`
}

type VCSReceipt struct {
	ID          RequestKey        `json:"id"`
	Subject     VCSSubject        `json:"subject"`
	State       string            `json:"state"`
	Reason      string            `json:"reason,omitempty"`
	Fact        *VCSFact          `json:"fact,omitempty"`
	External    *ExternalDelivery `json:"external,omitempty"`
	Correlation string            `json:"correlation,omitempty"`
}

type VCSIntent struct {
	Receipt    VCSReceipt
	Caller     Caller
	Digest     SHA256
	Binding    SHA256
	Title      string
	Marker     string
	EffectKey  SHA256
	Body       string
	Attempt    int64
	Issued     bool
	LeaseUntil time.Time
}
