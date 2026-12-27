package ports

import (
	"context"
)

const CheckExecutionStartedEvent = "check_execution_started"
const CheckWaitMaxSeconds = 5

// CheckExecutionTx claims the existing owner-fenced dispatch before executing
// any command in an acceptance batch.
type CheckExecutionTx interface {
	StartCheckExecution(context.Context, CheckRequest, SHA256) error
}

// CheckExecution is a read-only receipt for one host dispatch.
type CheckExecution struct {
	ID          string                `json:"check_id,omitempty"`
	State       string                `json:"state"`
	Task        TaskID                `json:"task_id"`
	Run         RunID                 `json:"run_id,omitempty"`
	Attempt     Attempt               `json:"attempt,omitempty"`
	Generation  *Generation           `json:"generation,omitempty"`
	Class       string                `json:"execution_class,omitempty"`
	Source      InstanceID            `json:"source_instance,omitempty"`
	Dispatch    EventID               `json:"dispatch_event_id,omitempty"`
	Product     *ProductID            `json:"product_id,omitempty"`
	Input       *Revision             `json:"input_revision,omitempty"`
	InputDigest SHA256                `json:"input_sha256,omitempty"`
	Result      *CheckExecutionResult `json:"result,omitempty"`
}

// CheckExecutionDiagnostic exposes structured output from the recorded receipt.
type CheckExecutionDiagnostic struct {
	Criterion string    `json:"criterion_id"`
	Command   int       `json:"command_index"`
	Code      ErrorCode `json:"code"`
	ExitCode  int       `json:"returncode"`
}

type CheckExecutionResult struct {
	Event       EventID                    `json:"event_id"`
	Passed      bool                       `json:"passed"`
	Failure     *ErrorCode                 `json:"failure,omitempty"`
	ReceiptIDs  []string                   `json:"receipt_ids"`
	Failed      []string                   `json:"failed_criteria"`
	Diagnostics []CheckExecutionDiagnostic `json:"diagnostics,omitempty"`
}

// CheckProgress keeps an in-flight execution distinct from the latest settled
// receipt in the same run. Either can be absent when the ledger has a gap.
type CheckProgress struct {
	Current     *CheckExecution `json:"current,omitempty"`
	LastSettled *CheckExecution `json:"last_settled,omitempty"`
}

// FrozenCheckFiles retains the original base even when a DAG member receives
// a newer integration base. Its digest is derived from the frozen document.
type FrozenCheckFiles struct {
	Base   GitOID            `json:"base_commit"`
	Files  []FrozenCheckFile `json:"files"`
	Digest SHA256            `json:"-"`
}

type FrozenCheckFile struct {
	Path   string `json:"path"`
	Digest SHA256 `json:"sha256"`
	Mode   string `json:"mode"`
}

type CheckFileViolation struct {
	Path   string
	Reason string
}

type CheckFileObserver interface {
	ObserveCheckFiles(context.Context, Worktree, FrozenSpec) ([]CheckFileViolation, error)
}

func (s FrozenSpec) CheckFilesDigest() SHA256 {
	if s.CheckFiles == nil {
		return ""
	}
	return s.CheckFiles.Digest
}
