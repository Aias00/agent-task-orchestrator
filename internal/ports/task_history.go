package ports

import (
	"context"
	"errors"
	"time"
)

const (
	WorktreeRemovalIntentEvent   = "worktree_removal_intent"
	WorktreeRemovalPreparedEvent = "worktree_removal_prepared"
)

type TaskHistoryAction string

const (
	HistoryWithdraw  TaskHistoryAction = "withdraw"
	HistorySupersede TaskHistoryAction = "supersede"
	HistoryArchive   TaskHistoryAction = "archive"
	HistoryRestore   TaskHistoryAction = "restore"
	HistoryRetire    TaskHistoryAction = "retire"
)

type TaskHistoryView string

const (
	HistoryDefault           TaskHistoryView = ""
	HistoryOnly              TaskHistoryView = "history"
	HistoryArchived          TaskHistoryView = "archived"
	HistoryAll               TaskHistoryView = "all"
	HistoryPendingAcceptance TaskHistoryView = "pending-acceptance"
)

type TaskHistoryRequest struct {
	Task   TaskID
	Action TaskHistoryAction
	By     TaskID
	Reason string
	Key    *RequestKey
}

type TaskHistoryReceipt struct {
	ID     int64             `json:"receipt_id"`
	Task   TaskID            `json:"task_id"`
	Action TaskHistoryAction `json:"action"`
	By     TaskID            `json:"replacement_task_id,omitempty"`
	Actor  PrincipalID       `json:"actor"`
	Reason string            `json:"reason,omitempty"`
	At     time.Time         `json:"recorded_at"`
}

type TaskHistorySummary struct {
	Intent           *TaskHistoryReceipt `json:"intent,omitempty"`
	Visibility       *TaskHistoryReceipt `json:"visibility,omitempty"`
	Retirement       *TaskHistoryReceipt `json:"retirement,omitempty"`
	Archived         bool                `json:"archived"`
	InheritedArchive bool                `json:"inherited_archive,omitempty"`
}

type TaskHistoryPage struct {
	Receipts   []TaskHistoryReceipt `json:"receipts"`
	NextCursor *int64               `json:"next_cursor,omitempty"`
}

// TaskHistoryReader returns caller-authorized receipts in descending ID order.
type TaskHistoryReader interface {
	TaskHistory(context.Context, Caller, TaskID, InputPage) (TaskHistoryPage, error)
}

type TaskRetirementConfirmation struct {
	Token  SHA256      `json:"token"`
	Actor  PrincipalID `json:"actor"`
	Reason string      `json:"reason"`
}

type TaskRetirementItem struct {
	Task     TaskID              `json:"task_id"`
	Checkout TaskID              `json:"checkout_id,omitempty"`
	Action   string              `json:"action"`
	Reason   string              `json:"reason,omitempty"`
	Token    SHA256              `json:"confirmation_token,omitempty"`
	Audit    *TaskHistoryReceipt `json:"receipt,omitempty"`
}

type TaskRetirementPage struct {
	Items      []TaskRetirementItem `json:"items"`
	NextCursor *TaskID              `json:"next_cursor,omitempty"`
}

// RetirementReason returns stable diagnostics while keeping filesystem and
// execution details in the protected cleanup ledger.
func RetirementReason(err error) string {
	var api *APIError
	if errors.As(err, &api) {
		switch api.Message {
		case "checkout_missing_without_receipt", "checkout_has_local_changes", "checkout_has_git_operation",
			"checkout_index_unverified", "integration_ref_unverified", "product_commit_unverified",
			"checkout_has_unmerged_commits", "checkout_has_live_users", "checkout_use_check_failed",
			"checkout_safety_unverified", "checkout_locked", "manual_acceptance_pending", "task_not_terminal", "delivery_unsettled":
			return api.Message
		}
		return string(api.Code)
	}
	return "checkout_safety_unverified"
}
