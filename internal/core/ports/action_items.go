package ports

import (
	"context"
	"time"
)

const OpActionItems Operation = "action_items"

type ActionItemsRequest struct {
	IncludeViewDigest bool `json:"-"`
	QuestionsOnly     bool
	Repo              *RepoAlias
	Node              *NodeID
	ParentID          *TaskID
	Cursor            string
	Limit             int
}

type ActionItemType string

const (
	ActionQuestion            ActionItemType = "question"
	ActionAcceptance          ActionItemType = "manual_acceptance"
	ActionReconciliation      ActionItemType = "reconciliation"
	ActionProductChanged      ActionItemType = "product_changed"
	ActionNoticeFollowThrough ActionItemType = "notice_follow_through"
)

type ActionItem struct {
	QuestionKind   string               `json:"question_kind,omitempty"`
	Type           ActionItemType       `json:"item_type"`
	ID             string               `json:"item_id"`
	TaskID         TaskID               `json:"task_id"`
	ParentID       *TaskID              `json:"parent_task_id,omitempty"`
	Repo           RepoAlias            `json:"repo,omitempty"`
	RunID          *RunID               `json:"run_id"`
	Generation     *Generation          `json:"generation"`
	Source         string               `json:"source"`
	SourceInstance InstanceID           `json:"source_instance,omitempty"`
	SourceSeq      *Revision            `json:"source_seq,omitempty"`
	ObservedAt     *time.Time           `json:"observed_at"`
	Freshness      string               `json:"freshness"`
	AllowedActions []string             `json:"allowed_actions"`
	InputSHA       *SHA256              `json:"input_sha256,omitempty"`
	RecoveryEvent  *EventID             `json:"recovery_event_id,omitempty"`
	Occurrence     *DecisionOccurrence  `json:"occurrence,omitempty"`
	FollowThrough  *NoticeFollowThrough `json:"follow_through,omitempty"`
}

type ActionItemGap struct {
	Source         string     `json:"source"`
	SourceInstance InstanceID `json:"source_instance,omitempty"`
	TaskID         TaskID     `json:"task_id"`
	ObservedAt     *time.Time `json:"observed_at"`
	Code           string     `json:"code"`
}

type ActionItemsPage struct {
	ViewDigest     SHA256          `json:"view_digest,omitempty"`
	Items          []ActionItem    `json:"items"`
	Count          int             `json:"count"`
	HasMore        bool            `json:"has_more"`
	NextCursor     *string         `json:"next_cursor"`
	MissingSources []ActionItemGap `json:"missing_sources"`
}

type ActionItemsReader interface {
	ActionItems(context.Context, Caller, ActionItemsRequest) (ActionItemsPage, error)
}

const ActionObservationTTL = 90 * time.Second

// ActionObservation is the compact bound data carried by an existing checkpoint.
type ActionObservation struct {
	ReviewBudgetID      RequestID                        `json:"review_budget_id,omitempty"`
	RunID               *RunID                           `json:"run_id"`
	Generation          *Generation                      `json:"generation,omitempty"`
	Questions           []RequestID                      `json:"questions,omitempty"`
	QuestionOccurrences map[RequestID]DecisionOccurrence `json:"question_occurrences,omitempty"`
	Acceptance          *DecisionOccurrence              `json:"acceptance_occurrence,omitempty"`
	ProductID           ProductID                        `json:"product_id,omitempty"`
	InputSHA            *SHA256                          `json:"input_sha256,omitempty"`
	RecoveryEvent       *EventID                         `json:"recovery_event_id,omitempty"`
	ObservedAt          *time.Time                       `json:"observed_at,omitempty"`
	SourceSeq           *Revision                        `json:"source_seq,omitempty"`
}
