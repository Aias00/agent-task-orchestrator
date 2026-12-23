package ports

import "time"

// IssueEffectRequest binds a workbench action to a core task mutation.
type IssueEffectRequest struct {
	Issue     IssueID
	Target    TaskTarget
	Operation Operation
	Arguments map[string]any
}

type TriggerAdminRequest struct {
	Key      RequestKey  `json:"request_id"`
	Expected int64       `json:"expected_version"`
	Rule     TriggerRule `json:"rule"`
	RunAs    PrincipalID `json:"run_as,omitempty"`
}

type VCSWriteRequest struct {
	Key     RequestKey `json:"request_id"`
	Subject VCSSubject `json:"subject"`
	Title   string     `json:"title"`
	Body    string     `json:"body,omitempty"`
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
