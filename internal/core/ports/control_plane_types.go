package ports

import "time"

// IssueEffectRequest binds a workbench action to a core task mutation.
type IssueEffectRequest struct {
	Issue     IssueID
	Target    TaskTarget
	Operation Operation
	Arguments map[string]any
}

type TaskDeliveryReport struct {
	Source     string     `json:"source"`
	Ref        string     `json:"ref"`
	Actor      string     `json:"actor,omitempty"`
	At         *time.Time `json:"at,omitempty"`
	URL        string     `json:"url,omitempty"`
	Error      string     `json:"error,omitempty"`
	Provider   string     `json:"provider,omitempty"`
	Repository string     `json:"repository,omitempty"`
	Base       string     `json:"base,omitempty"`
	Commit     string     `json:"commit,omitempty"`
	State      string     `json:"state,omitempty"`
}

type TaskDeliveryFacts struct {
	TaskID  TaskID               `json:"task_id"`
	Reports []TaskDeliveryReport `json:"reports"`
	Repair  *IssueRepairLink     `json:"repair_link,omitempty"`
}

// IssueRepairLink locates the primary writable issue without disclosing
// membership, the identity of the owner or a proposal's contents.
type IssueRepairLink struct {
	Issue    IssueID  `json:"issue_id"`
	Revision Revision `json:"revision"`
	Pending  bool     `json:"pending"`
	Owner    bool     `json:"owner,omitempty"`
	Cancel   bool     `json:"can_cancel,omitempty"`
}

type PublishDraftResult struct {
	Issue    Issue            `json:"issue"`
	Dispatch *DispatchReceipt `json:"dispatch,omitempty"`
}

type BoardNoticeReceiptPage struct {
	Deliveries []BoardNotice `json:"deliveries"`
	Next       string        `json:"next_cursor,omitempty"`
}

type NotificationRoutePage struct {
	Routes []NotificationRoute `json:"routes"`
	Next   string              `json:"next_cursor,omitempty"`
}
