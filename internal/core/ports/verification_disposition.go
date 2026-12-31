package ports

import "context"

type VerificationPolicy string

const (
	VerificationObserveV1     VerificationPolicy = "observe_v1"
	VerificationFingerprintV1 VerificationPolicy = "fingerprint_v1"

	VerificationImplementation  = "implementation"
	VerificationHostEnvironment = "host_environment"
	VerificationUnknown         = "unknown"

	ErrCheckToolMissing        ErrorCode = "HOST_CHECK_TOOL_MISSING"
	ErrCheckDirectory          ErrorCode = "HOST_CHECK_DIRECTORY_UNAVAILABLE"
	ErrVerificationEnvironment ErrorCode = "VERIFICATION_ENVIRONMENT"

	VerificationDispositionEvent = "verification_disposition"
	VerificationRecheckEvent     = "verification_environment_recheck"
)

func (p VerificationPolicy) Effective() VerificationPolicy {
	if p == "" {
		return VerificationObserveV1
	}
	return p
}

func IsCheckEnvironmentCode(code ErrorCode) bool {
	return code == ErrCheckToolMissing || code == ErrCheckDirectory
}

type VerificationIssueKey struct {
	Criterion   string `json:"criterion_id"`
	Fingerprint SHA256 `json:"normalized_fingerprint"`
}

type VerificationIssue struct {
	VerificationIssueKey
	Attribution         string             `json:"attribution"`
	Responsible         string             `json:"responsible"`
	Basis               string             `json:"basis"`
	Code                ErrorCode          `json:"code"`
	ExitClass           string             `json:"exit_class"`
	CommandIndex        int                `json:"command_index,omitempty"`
	Identifiers         []string           `json:"identifiers,omitempty"`
	ReceiptID           string             `json:"receipt_id,omitempty"`
	CheckRowID          *int64             `json:"check_row_id,omitempty"`
	Probe               *CheckFailureProbe `json:"diagnostic_probe,omitempty"`
	AutoReworks         int                `json:"auto_reworks"`
	EnvironmentRechecks int                `json:"environment_rechecks"`
}

type VerificationDisposition struct {
	Event            EventID             `json:"event_id,omitempty"`
	Run              RunID               `json:"run_id"`
	Attempt          Attempt             `json:"attempt"`
	Product          ProductID           `json:"product_id"`
	InputRevision    Revision            `json:"input_revision"`
	Dispatch         *EventID            `json:"check_dispatch_id,omitempty"`
	Guardrail        *EventID            `json:"guardrail_event_id,omitempty"`
	Policy           VerificationPolicy  `json:"policy"`
	Action           string              `json:"action"`
	Reason           string              `json:"reason"`
	Responsible      string              `json:"responsible"`
	RepairAuthorized bool                `json:"repair_authorized"`
	Issues           []VerificationIssue `json:"issues"`
}

type VerificationLedger struct {
	Policy               VerificationPolicy       `json:"policy"`
	Latest               *VerificationDisposition `json:"latest,omitempty"`
	EnvironmentCandidate *ProductID               `json:"environment_candidate_id,omitempty"`
	// Issues contains the last evidence and accumulated counts for each key.
	Issues   []VerificationLedgerIssue     `json:"issues"`
	History  []VerificationDisposition     `json:"history,omitempty"`
	Rechecks []VerificationRecheckEvidence `json:"environment_recheck_history,omitempty"`
}

type VerificationRecheckEvidence struct {
	Event         EventID                `json:"event_id,omitempty"`
	Run           RunID                  `json:"run_id"`
	FailureEvent  EventID                `json:"failure_event_id"`
	Product       ProductID              `json:"product_id"`
	Issues        []VerificationIssueKey `json:"issues"`
	WorkerRun     RunID                  `json:"worker_run_id,omitempty"`
	WorkerAttempt Attempt                `json:"worker_attempt,omitempty"`
}

type VerificationLedgerIssue struct {
	VerificationIssue
	Event         EventID   `json:"event_id"`
	Run           RunID     `json:"run_id"`
	Product       ProductID `json:"product_id"`
	InputRevision Revision  `json:"input_revision"`
}

type VerificationDecision struct {
	// The execution host supplies its authenticated workflow/cluster
	// authority only for the split-store path.
	Ledger         BudgetAuthority `json:"-"`
	Run            RunBinding
	Product        ProductID
	Input          InputSnapshot
	Dispatch       *EventRef
	Guardrail      bool
	RepairEligible bool
}

type VerificationDispositionTx interface {
	DecideVerification(context.Context, VerificationDecision) (VerificationDisposition, error)
	BindVerificationRecheck(context.Context, RunBinding, ProductID) (bool, error)
}

type VerificationLedgerReader interface {
	ReadVerificationLedger(context.Context, TaskBinding, bool) (*VerificationLedger, error)
}

type VerificationRecoveryReader interface {
	VerificationRecoveryCandidate(context.Context, TaskBinding) (*ProductID, error)
}
