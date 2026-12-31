package ports

import "context"

// BudgetPolicy is derived from the frozen contract. The authority never
// accepts a cap, counter, group ID or consumption delta from a dispatch.
type BudgetPolicy struct {
	MaxAttempts, ReviewLimit int
	Verification             VerificationPolicy
	Reviewer                 SHA256
	Members                  []string
	CrossReview              bool
	// Single-format slots use ACPX, whose adapter does not retry invalid output.
	SingleFormat []string
}

// BudgetHead is a fenced authority binding. Version is a ledger cursor,
// independent of the run owner and control epochs.
type BudgetHead struct {
	Location ExecutionLocation
	Fence    Epoch
	Contract SHA256
}

type BudgetWindow struct {
	Limit, Used, Reserved int
	Total                 int64
	Series                SHA256
}

type BudgetSnapshot struct {
	Uncertain                       int
	Group                           SHA256
	Head                            BudgetHead
	Version                         int64
	Policy                          BudgetPolicy
	Execution, Verification, Review BudgetWindow
	Approved                        int
	Pending                         int
	PendingQuestion                 RequestID
	Cursor                          SHA256
	Open                            int
}

type BudgetStage string

const (
	BudgetWorker     BudgetStage = "worker_dispatch_open"
	BudgetChecks     BudgetStage = "verification_dispatch_open"
	BudgetGuardrail  BudgetStage = "guardrail_violation"
	BudgetReview     BudgetStage = "review_round"
	BudgetReviewCall BudgetStage = "review_dispatch_open"
)

type BudgetStep string

const (
	BudgetPrepare   BudgetStep = "prepare"
	BudgetReserve   BudgetStep = "reserve"
	BudgetIssue     BudgetStep = "issue"
	BudgetUnknown   BudgetStep = "unknown"
	BudgetSettle    BudgetStep = "settle"
	BudgetApprove   BudgetStep = "grant"
	BudgetAdvance   BudgetStep = "advance"
	BudgetClose     BudgetStep = "close"
	BudgetNewReview BudgetStep = "repair_order"
	BudgetRecheck   BudgetStep = "environment_recheck"
)

type BudgetRun struct {
	Head             BudgetHead
	Run              RunID
	Owner            OwnerID
	OwnerEpoch       Epoch
	Kind             RunKind
	VerificationOnly bool
}

// BudgetAction references a durable execution intention. Review calls carry
// their own dispatch ID and refer to the round's permit, never another unit.
type BudgetAction struct {
	Stage         BudgetStage
	Attempt       Attempt
	Intent        EventID
	Payload       SHA256
	Product       ProductID
	Input         SHA256
	Config        SHA256
	Round         int
	RoundPermit   SHA256
	Member        string
	Phase         ReviewPhase
	FormatAttempt int
	Previous      SHA256
	RepairPermit  SHA256
	RepairProduct ProductID
	RepairReceipt EventID
}

type BudgetApproval struct {
	Question    RequestID
	Kind        string
	Answer      string
	Actor       PrincipalID
	AnswerEvent EventID
	Product     ProductID
	LastVerdict EventID
	VerdictRun  RunID
	Evidence    SHA256
}

type BudgetCheckResult struct {
	Passed  bool
	Failure *ErrorCode
	// Existing no-progress, guardrail and worktree eligibility. The ledger
	// independently enforces the frozen policy and the inherited allowances.
	RepairEligible bool
	Issues         []VerificationIssue
}

// HistoricalReviewCall is a resolved dispatch from a pre-ledger round. The
// importer checks every member, phase and format attempt before replaying
// the single durable verdict. Live calls require individual authority permits.
type HistoricalReviewCall struct {
	Open, Resolved   EventID
	Member           string
	Phase            ReviewPhase
	FormatAttempt    int
	Config, Evidence SHA256
}

type BudgetResult struct {
	PriorCalls  []HistoricalReviewCall
	Effect      EffectState
	Receipt     EventID
	Evidence    SHA256
	Worker      WorkerStatus
	WorkerError ErrorCode
	Checks      *BudgetCheckResult
	Verdict     string
	ReviewID    int64
	CallStatus  string
}

// BudgetEvent is private to the authenticated execution/authority path.
// Intent and receipt IDs refer to real rows in the bound evidence instance.
type BudgetEvent struct {
	Step           BudgetStep
	ExpectedCursor SHA256
	Run            BudgetRun
	Action         BudgetAction
	Permit         SHA256
	Receipt        EventID
	Evidence       SHA256
	Result         *BudgetResult
	Grant          *BudgetApproval
	Repair         *RepairInputSource
	Recheck        *VerificationRecheckEvidence
	Next           *BudgetHead
	NextReviewer   SHA256
}

type BudgetDecision struct {
	Run        BudgetRun
	RequestSHA SHA256
	BudgetSnapshot
	Permit         SHA256
	Phase          string
	Action, Reason string
	RepairPermit   SHA256
	Issues         []VerificationIssue
	GrantApplied   RequestID
}

// BudgetHistory is an ordered, complete stream from the sealed evidence
// reader, including preparations and zero-consumption terminal receipts.
type BudgetHistory struct {
	Source BudgetHead
	Policy BudgetPolicy
	Runs   []BudgetRunHistory
	Digest SHA256
}

// ArchivedBudgetPolicy is attested by the execution archive for a previous
// generation. Only the effective reviewer and its adapter-specific call rules
// may differ. The admission limits always come from the sealed group.
type ArchivedBudgetPolicy struct {
	Generation   Generation
	Contract     SHA256
	Reviewer     SHA256
	SingleFormat []string
}

type BudgetRunHistory struct {
	Prior                         *ArchivedBudgetPolicy
	Prepared, Settled             EventID
	Run                           RunID
	Stage, Spec, Limits, Receipts SHA256
	Events                        []BudgetEvent
}

type BudgetAuthority interface {
	IssuedBudgetPermit(context.Context, BudgetRun, SHA256) (bool, error)
	SeedBudget(context.Context, BudgetHistory) (BudgetSnapshot, error)
	ApplyBudgetEvent(context.Context, BudgetEvent) (BudgetDecision, error)
	ReadBudget(context.Context, ExecutionLocation) (BudgetSnapshot, error)
	BudgetIssueUsage(context.Context, ExecutionLocation, VerificationIssueKey) (VerificationLedgerIssue, error)
}

// BudgetDelivery stores the execution-side effect and its authority receipt.
// A replay can deliver an existing receipt but cannot acquire the external
// dispatch claim a second time.
type BudgetDelivery struct {
	Key      SHA256
	Event    BudgetEvent
	Decision *BudgetDecision
}

type BudgetExecutionJournal interface {
	PendingBudgetEvents(context.Context, BudgetRun) ([]BudgetDelivery, error)
	ConfirmBudgetEvent(context.Context, BudgetDelivery, BudgetDecision) error
	ClaimBudgetEffect(context.Context, RunBinding, BudgetDelivery) (bool, error)
}

// BudgetEffectHost is implemented by the execution store that owns the native
// dispatch log. IssueBudgetEffect persists an issue witness before the CAS.
type BudgetEffectHost interface {
	BudgetExecutionJournal
	SuccessorBudgets() BudgetAuthority
	IssueBudgetEffect(context.Context, RunBinding, BudgetRun, BudgetStage, EventID) (BudgetDelivery, error)
}
