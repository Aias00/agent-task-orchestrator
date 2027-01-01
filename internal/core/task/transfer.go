package task

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// FrozenTransfer carries a freshly authorized witness into a storage transaction.
// It cannot be reconstructed from an incoming request.
type FrozenTransfer struct {
	Intent           ports.SHA256
	Preview, Current TakeoverSeal
	Old              ports.TaskRecord
	Change           contract.SuccessorChange
	Witness          SuccessorWitness
	ExpectedVersion  int64
	Transfer         ports.BudgetEvent
}

type ClusterTransfer struct {
	Request ports.RequestIntent
	Frozen  FrozenTransfer
	Seed    *ports.BudgetHistory
	Head    ports.BudgetHead
	Cursor  ports.SHA256
}

type ClusterSuccessorReceipt struct {
	Intent  ports.SHA256    `json:"intent_id"`
	Digest  ports.SHA256    `json:"request_sha256"`
	Source  ports.TaskID    `json:"source"`
	Target  ports.TaskID    `json:"successor"`
	Run     ports.RunID     `json:"run_id"`
	Command ports.CommandID `json:"command_id"`
	Group   ports.SHA256    `json:"budget_group_id"`
	Version int64           `json:"budget_version"`
	Seal    ports.SHA256    `json:"takeover_source_sha256"`
	Diff    ports.SHA256    `json:"diff_sha256"`
}

// SuccessorSubmit is controller-only command data. An ordinary submit has
// an empty body and cannot select a run ID or a budget binding.
type SuccessorSubmit struct {
	Head     ports.BudgetHead      `json:"_successor_head"`
	Run      ports.RunID           `json:"_successor_run"`
	Intent   ports.SHA256          `json:"_successor_intent"`
	Reviewer *ports.ReviewerConfig `json:"_successor_reviewer,omitempty"`
}

// ClusterDelivery contains only the recipient's approved references, never
// plaintext, and travels over the authenticated execution authority RPC.
type ClusterDelivery struct {
	Origin     ports.TaskBinding
	Grant      ports.RoleGrant
	Selections []HandoffSelection
}
