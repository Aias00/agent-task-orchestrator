// Package publication recommends one step from an authorized publication
// snapshot. Its values are transient and have no persistence or execution API.
package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

type Scope struct {
	Repository ports.RepoKey
	Task       ports.TaskID
}

type Input struct {
	Revision ports.Revision
	Digest   ports.SHA256
}

type Artifact struct {
	Scope
	Spec          ports.SHA256
	Base          ports.GitOID
	AcceptanceRun ports.RunID
	Product       ports.ProductID
	Tree          ports.GitOID
	Input         Input
}

type LandingID struct {
	Artifact
	Candidate ports.GitOID
	Ref       string
}

type Delivery struct {
	LandingID
	Head   ports.GitOID
	Remote ports.SHA256
}

// RequestID is assigned by the authority, including for an admitted keyless
// invocation. The public idempotency key is scoped to actor and task.
type RequestID struct {
	Scope
	Actor   ports.PrincipalID
	ID      string
	Key     ports.RequestKey
	Digest  ports.SHA256
	Command string
}

type Holder struct {
	Owner ports.OwnerID
	Epoch ports.Epoch
	Node  ports.NodeBinding
}

type AttemptID struct {
	Request  RequestID
	Delivery Delivery
	Run      ports.RunID
	Sequence uint64
	Holder   Holder
}

// Quality describes how the value was read. Its applicability is determined
// separately by comparison with the operation's complete identity.
type Quality uint8

const (
	Unreadable Quality = iota
	Verified
	Missing
	Contradictory
)

type Protocol uint8

const (
	UnknownProtocol Protocol = iota
	Legacy
	Fenced
)

type Writer uint8

const (
	WriterUnknown Writer = iota
	WriterExcluded
	WriterMayAct
)

// Absence applies only to the step whose slot contains it. All four facts
// must be sampled independently before missing intent can establish no effect.
type Absence struct {
	Record         Quality
	Continuous     bool
	IntentBeforeIO bool
	Exclusive      bool
	WriterExcluded bool
}

type AbsenceGap uint8

const (
	MissingRecordSample AbsenceGap = 1 << iota
	MissingContinuity
	MissingPriorIntent
	MissingExclusion
	MissingWriterFence
)

type Intent uint8

const (
	Observe Intent = iota + 1
	Recover
	Publish
)

type Mode uint8

const (
	LocalOnly Mode = iota + 1
	Push
)

type Request struct {
	Intent  Intent
	Request RequestID
	Mode    Mode
	// Continue names an internal continuation of the admitted request. It
	// uses the original ID and still needs the current owner and row versions.
	Continue bool
	// Unsupported signals an option the caller could not faithfully normalize.
	Unsupported bool
}

type Access struct {
	Scope
	Actor                                       ports.PrincipalID
	ReadRepository, ReadRequest, ObserveBinding bool
	WriteTask, WriteRepository, WriteNode       bool
	ControlTask                                 bool
	Settle                                      bool
}

type Versions struct {
	Task, Control, Lease uint64
	Holder               Holder
}

type Current struct {
	Versions
	Run       ports.RunID
	Input     Input
	Stop      bool
	Exclusive bool
	// FencedProtocol is the current authority's verified write capability.
	FencedProtocol bool
}

type Stage uint8

const (
	HostAttempt Stage = iota + 1
	HostRequest
	NodeLog
	ControlCommand
	Done
)

// Cursor identifies the first applicable unsettled row in authoritative
// order. Version belongs to that row. Owner is the current row authority.
type Cursor struct {
	Next    Stage
	Version uint64
	Owner   Holder
}

type LocalResult uint8

const (
	LocalUnknown LocalResult = iota
	LocalLanded
	LocalEmpty
)

type SendResult uint8

const (
	SendUnknown SendResult = iota
	NotSent
	Sent
	Rejected
	TargetSatisfied
)

type Rejection uint8

const (
	NoRejection Rejection = iota
	OtherRejection
	NonFastForward
	FetchFirst
)

type Result struct {
	Local     LocalResult
	Send      SendResult
	Rejection Rejection
}

type RequestState uint8

const (
	Admitted RequestState = iota + 1
	Reservation
	Archived
)

// RequestPhase is positive evidence of the durable admission phase.
// The zero value leaves the phase unknown.
type RequestPhase uint8

const (
	Pristine RequestPhase = iota + 1
	InProgress
)

type RequestRecord struct {
	ID     RequestID
	Proof  Quality
	State  RequestState
	Writer Writer
	// Mode comes from the admitted arguments bound to ID.Digest. An older
	// record without this field can support recovery, replay, and observation.
	Mode Mode
	// Phase distinguishes an untouched admission from a verified transition
	// to internal execution. A generic pending status establishes neither.
	Phase RequestPhase
	// Origin is the original local landing, if this request has one.
	Origin LandingID
	// SettledAttempt binds an archived result to its original send, if any.
	SettledAttempt AttemptID
	Cursor         Cursor
	Result         Result
	// MissingStart covers the first durable transition into publication
	// execution, which must precede every publication effect for the request.
	MissingStart Absence
	// MissingSend is specific to the reservation's send boundary.
	MissingSend Absence
}

type CheckoutState uint8

const (
	CheckoutPending CheckoutState = iota + 1
	CheckoutSynced
	CheckoutUnneeded
)

type Checkout struct {
	// ID identifies the registered Git management directory and incarnation.
	ID    string
	State CheckoutState
	Proof Quality
	// Base and trees bind the original sync plan, including repair sync bases.
	Base, OldTree, NewTree ports.GitOID
	Marker                 string
	LockOwner              Holder
	Overlap                bool
}

type LandingShape uint8

const (
	FastForward LandingShape = iota + 1
	Linear
	RepairMerge
	Equivalent
)

type LandingState uint8

const (
	Prepared LandingState = iota + 1
	Updated
)

type Landing struct {
	ID           LandingID
	Origin       RequestID
	Run          ports.RunID
	Proof        Quality
	Protocol     Protocol
	State        LandingState
	Writer       Writer
	Row          uint64
	Previous     ports.GitOID
	Head         ports.GitOID
	Shape        LandingShape
	Witness      Quality
	Remote       ports.SHA256
	Checkout     Checkout
	Fallback     bool
	CreateTarget bool
	// CASNotApplied is positive evidence for this prepared operation.
	CASNotApplied bool
}

type AttemptState uint8

const (
	Unclaimed AttemptState = iota + 1
	Claimed
	Closed
)

type Receipt struct {
	ID    AttemptID
	Proof Quality
	// Protocol Legacy cannot report a precise terminal send result here.
	Protocol Protocol
	Send     SendResult
	Rejected Rejection
}

type Observation uint8

const (
	RemoteUnknown Observation = iota
	RemoteContains
	RemoteDoesNotContain
)

type RemoteObservation struct {
	Delivery Delivery
	Proof    Quality
	State    Observation
	// StableHistory covers repository identity, history and the target sample.
	StableHistory bool
}

type Attempt struct {
	ID       AttemptID
	Proof    Quality
	Protocol Protocol
	State    AttemptState
	Writer   Writer
	Cursor   Cursor
	// Result is the persisted terminal result of a closed attempt.
	Result      Result
	Receipts    []Receipt
	Observation RemoteObservation
}

type TargetState uint8

const (
	TargetUnknown TargetState = iota
	// Before CAS, the target is at or a verified descendant of Previous.
	TargetExpected
	TargetAdvanced
	TargetUnsafe
	TargetIdentityChanged
	// After CAS, the target is at or a verified descendant of TargetWitness.
	TargetLanded
	TargetContainsLanding
)

type PreflightState uint8

const (
	PreflightUnknown PreflightState = iota
	PreflightPassed
	PreflightSatisfied
	PreflightDenied
	PreflightRepairableAdvance
)

type Preflight struct {
	Delivery Delivery
	Proof    Quality
	State    PreflightState
	Head     ports.GitOID
}

type Repair struct {
	// Plan, Round and MaxAttempts come from the persisted repair plan/spec.
	Plan        ports.SHA256
	Landing     LandingID
	Round       int
	MaxAttempts int
	Automatic   bool
	// Continuation uses the existing local or cluster repair admission gate.
	Continuation Quality
	// Replayed identifies a plan already recorded for this exact trigger.
	Replayed bool
	// Rejection identifies the exact previously settled triggering attempt.
	Rejection AttemptID
}

// AcceptanceEvidence carries the verdict from the existing acceptance gate,
// including the applicable check and review policy.
type AcceptanceEvidence struct {
	Artifact Artifact
	Proof    Quality
}

type TaskRefEvidence struct {
	Artifact Artifact
	Ref      string
	Expected ports.GitOID
	Commit   ports.GitOID
	Proof    Quality
	Protocol Protocol
}

type Plan struct {
	Landing LandingID
	// TaskRef evidence is independent of the target's old and landed heads.
	TaskRef                        TaskRefEvidence
	Previous, TargetHead           ports.GitOID
	TargetWitness                  ports.GitOID
	CheckoutID                     string
	Owner                          Holder
	Run                            ports.RunID
	Acceptance                     AcceptanceEvidence
	Checkout, History              Quality
	Target                         TargetState
	Empty                          bool
	CreateTarget, CreateAuthorized bool
	MissingLanding                 Absence
	FallbackToMain                 bool
	Preflight                      Preflight
	NextAttempt                    AttemptID
	MissingAttempt                 Absence
	Repair                         Repair
}

// Facts is the adapter boundary. Records can be incomplete, contradictory,
// historical or duplicated. All versions and observations must describe one
// authority sample. Verified describes the source and its proof, not whether
// its binding matches this operation.
type Facts struct {
	Access  Access
	Current Current
	// Inventory attests that all relevant outstanding records were sampled,
	// including other tasks sharing CheckoutID. It cannot prove a step absent.
	Inventory Quality
	// CheckoutID is the sampled actual checkout, including recovery calls.
	CheckoutID string
	Requests   []RequestRecord
	Landings   []Landing
	Attempts   []Attempt
	Receipts   []Receipt
	Plan       Plan
}

type Action string

const (
	Deny           Action = "deny"
	Watch          Action = "observe"
	Wait           Action = "wait"
	Replay         Action = "replay"
	SyncCheckout   Action = "sync_checkout"
	Settle         Action = "settle"
	Skip           Action = "skip"
	PrepareLanding Action = "prepare_landing"
	UpdateTarget   Action = "update_target"
	RegisterSend   Action = "register_send"
	ClaimAndStart  Action = "claim_and_start_once"
	Reaccept       Action = "request_reacceptance"
)

type Reason string

const (
	Unauthorized       Reason = "unauthorized"
	RequestConflict    Reason = "request_conflict"
	EvidenceConflict   Reason = "evidence_conflict"
	EvidenceUnknown    Reason = "evidence_unknown"
	Unsupported        Reason = "unsupported"
	ArchivedResult     Reason = "archived_result"
	ReconcileOriginal  Reason = "reconcile_original"
	OutstandingWriter  Reason = "outstanding_writer"
	CheckoutConflict   Reason = "checkout_conflict"
	CheckoutNeedsSync  Reason = "checkout_needs_sync"
	SharedCheckout     Reason = "shared_checkout"
	OriginalOutcome    Reason = "original_outcome"
	ObservationOnly    Reason = "observation_only"
	NoRecovery         Reason = "no_recovery"
	CurrentAuthority   Reason = "current_authority"
	ModeUnverified     Reason = "mode_unverified"
	CurrentInput       Reason = "current_input"
	AcceptanceRequired Reason = "acceptance_required"
	StopRequested      Reason = "stop_requested"
	LandingUnverified  Reason = "landing_unverified"
	TargetUnverified   Reason = "target_unverified"
	AbsenceUnproven    Reason = "absence_unproven"
	EmptyProduct       Reason = "empty_product"
	LandedLocally      Reason = "landed_locally"
	RemoteUnverified   Reason = "remote_unverified"
	RemoteAlreadyMet   Reason = "remote_already_met"
	NewLanding         Reason = "new_landing"
	PreparedLanding    Reason = "prepared_landing"
	NewAttempt         Reason = "new_attempt"
	UnclaimedAttempt   Reason = "unclaimed_attempt"
	TargetMoved        Reason = "target_moved"
	ExactRejection     Reason = "exact_rejection"
	RepairAdmission    Reason = "repair_admission"
	RepairBudget       Reason = "repair_budget"
	RepairRecorded     Reason = "repair_recorded"
)

// Protection augments the normal task control rules. TaskBusy holds STOP,
// input and cleanup on the scoped task and prevents independent publication.
// CheckoutBusy also holds conflicting checkout work by another task.
type Protection struct {
	TaskBusy, CheckoutBusy bool
}

type EvidenceNeeded string

const (
	WriterFence         EvidenceNeeded = "writer_fence"
	BoundAttemptOutcome EvidenceNeeded = "bound_attempt_outcome"
	SharedRowOutcome    EvidenceNeeded = "shared_row_outcome"
	AdmissionPhase      EvidenceNeeded = "admission_phase"
	OriginalState       EvidenceNeeded = "original_state"
	CompleteSnapshot    EvidenceNeeded = "complete_snapshot"
)
