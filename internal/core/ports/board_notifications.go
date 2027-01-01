package ports

import (
	"context"
	"encoding/json"
	"time"
)

const (
	OpBoardNotificationRead  Operation = "board_notification_read"
	OpBoardNotificationRoute Operation = "board_notification_route"
	OpBoardNotificationSend  Operation = "board_notification_send"
)

type NotificationChannel string

const (
	ChannelCodex          NotificationChannel = "codex"
	ChannelFeishu         NotificationChannel = "feishu"
	ChannelWorkbenchInbox NotificationChannel = "workbench_inbox"
)

type BoardNoticeKind string

const (
	BoardNoticeQuestion   BoardNoticeKind = "question"
	BoardNoticeAcceptance BoardNoticeKind = "manual_acceptance"
	BoardNoticeBlocked    BoardNoticeKind = "blocked"
	BoardNoticeCompleted  BoardNoticeKind = "completed"
	BoardNoticeStopped    BoardNoticeKind = "stopped"
	BoardNoticeFailed     BoardNoticeKind = "failed"
	BoardNoticeStalled    BoardNoticeKind = "stalled"
)

type NotificationRoute struct {
	ID      string              `json:"route_id"`
	Owner   PrincipalID         `json:"-"`
	Root    TaskID              `json:"root_task_id"`
	Task    TaskID              `json:"task_id"`
	Channel NotificationChannel `json:"channel"`
	Target  string              `json:"target"`
	Events  []BoardNoticeKind   `json:"events"`
	Revoked bool                `json:"revoked"`
}

type BoardNoticeState string

const (
	BoardNoticePending   BoardNoticeState = "pending"
	BoardNoticeUncertain BoardNoticeState = "uncertain"
	BoardNoticeSent      BoardNoticeState = "sent"
	BoardNoticeCancelled BoardNoticeState = "cancelled"
)

// BoardNotice is a bounded disclosure. External consumers use ID as the
// delivery idempotency key and Attempt to bind a confirmation to Begin.
type BoardNotice struct {
	Summary        string          `json:"summary,omitempty"`
	InvalidSummary bool            `json:"-"`
	Outcome        *NoticeOutcome  `json:"outcome,omitempty"`
	OutcomeChanged bool            `json:"outcome_changed,omitempty"`
	ID             string          `json:"delivery_id"`
	RouteID        string          `json:"route_id"`
	Kind           BoardNoticeKind `json:"kind"`
	ExecutionBinding
	ProductID    ProductID                `json:"product_id,omitempty"`
	Settlement   *ExecutionProductBinding `json:"settlement,omitempty"`
	OccurrenceID string                   `json:"occurrence_id,omitempty"`
	Incident     SHA256                   `json:"incident_id,omitempty"`
	// Read-only destination claim from before acceptance and completion were
	// separate delivery incidents. It never authorizes a send or confirmation.
	PriorDeliveryIncident SHA256               `json:"-"`
	Responsible           ExecutionResponsible `json:"responsible,omitempty"`
	Reason                ErrorCode            `json:"reason,omitempty"`
	State                 BoardNoticeState     `json:"state"`
	Attempt               string               `json:"attempt_id,omitempty"`
	Receipt               string               `json:"receipt_id,omitempty"`
	Path                  string               `json:"path"`
	UpdatedAt             *time.Time           `json:"updated_at,omitempty"`
	DeliveryIssue         ErrorCode            `json:"delivery_issue,omitempty"`
	// The acknowledgement of an expiry summary belongs to the summary
	// entry. The source notice retains its own cancelled disposition.
	SummaryOf string `json:"summary_of,omitempty"`
}

// UnmarshalJSON isolates the optional projection without relaxing the route,
// occurrence, product, or delivery fields. A damaged intent is not a legacy
// intent: it may be confirmed but cannot pass pre-send verification.
func (n *BoardNotice) UnmarshalJSON(raw []byte) error {
	type wire BoardNotice
	var row struct {
		wire
		Summary json.RawMessage `json:"summary"`
		Outcome json.RawMessage `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return err
	}
	*n = BoardNotice(row.wire)
	if len(row.Summary) > 0 && (len(row.Summary) > 4096 || row.Summary[0] != '"' || json.Unmarshal(row.Summary, &n.Summary) != nil) {
		n.Summary, n.InvalidSummary = "", true
	}
	if len(row.Outcome) > 0 && (len(row.Outcome) > 2048 || row.Outcome[0] != '{' || json.Unmarshal(row.Outcome, &n.Outcome) != nil) {
		n.Outcome, n.InvalidSummary = nil, true
	}
	return nil
}

// BoardNotificationStore persists routes and arbitrates transitions. Advance
// checks the old state and attempt, and requires an active route for send intent.
type BoardNotificationStore interface {
	PutNotificationRoute(context.Context, NotificationRoute) (NotificationRoute, error)
	NotificationRoute(context.Context, string) (NotificationRoute, error)
	NotificationRoutes(context.Context, PrincipalID, NotificationChannel, string, int) ([]NotificationRoute, error)
	NotificationRoutesActive(context.Context, PrincipalID, NotificationChannel, []string) (bool, error)
	RevokeNotificationRoute(context.Context, PrincipalID, string) (bool, error)
	PutBoardNotice(context.Context, BoardNotice) (BoardNotice, error)
	BoardNotice(context.Context, string, string) (BoardNotice, error)
	BoardNoticeReceipts(context.Context, string, BoardNoticeState, string, int) ([]BoardNotice, error)
	AdvanceBoardNotice(context.Context, BoardNotice, BoardNotice) (bool, error)
}
