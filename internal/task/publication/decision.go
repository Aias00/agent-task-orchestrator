package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// Decision exposes one typed recommendation. An empty decision denies and
// carries no step. Step values contain copies of the sampled bindings.
type Decision struct {
	step       Step
	reason     Reason
	protection Protection
}

func (d Decision) Action() Action {
	if d.step == nil {
		return Deny
	}
	return d.step.action()
}

func (d Decision) Reason() Reason {
	if d.reason == "" {
		return EvidenceUnknown
	}
	return d.reason
}

func (d Decision) Protection() Protection { return d.protection }

func (d Decision) Step() Step { return d.step }

type Step interface{ action() Action }

// LandingBinding identifies the original operation even when the current
// publication or recovery request uses a different execution run.
type LandingBinding struct {
	ID           LandingID
	Origin       RequestID
	Run          ports.RunID
	Row          uint64
	Previous     ports.GitOID
	CreateTarget bool
}

func (l landingBinding) export() LandingBinding {
	return LandingBinding{l.id, l.origin, l.run, l.row, l.previous, l.createTarget}
}

type CheckoutLocation struct {
	Landing LandingBinding
	Head    ports.GitOID
	State   Checkout
}

type EvidenceLocation struct {
	Request RequestID
	Attempt AttemptID
	Stage   Stage
	Row     uint64
	Needs   EvidenceNeeded
	Absence AbsenceGap
}

type Refusal struct {
	Absence  AbsenceGap
	Checkout CheckoutLocation
}

type Waiting struct {
	Evidence EvidenceLocation
	Checkout CheckoutLocation
}

type Observing struct {
	Evidence   EvidenceLocation
	Checkout   CheckoutLocation
	Outcome    Outcome
	RepairPlan ports.SHA256
}

type ReplayResult struct {
	Request RequestID
	Outcome Outcome
}

type Outcome struct{ value terminal }

func (o Outcome) Result() (Result, bool) { return o.value.result() }

type CheckoutSync struct {
	Checkout   CheckoutLocation
	RequestRow uint64
	Versions   Versions
}

type AttemptSettlement struct {
	Attempt  AttemptID
	Row      uint64
	Versions Versions
	Outcome  Outcome
}

type SharedSettlement struct {
	Request  RequestID
	Landing  LandingBinding
	Head     ports.GitOID
	Attempt  AttemptID
	stage    Stage
	Row      uint64
	Versions Versions
	Outcome  Outcome
}

func (s SharedSettlement) Stage() Stage { return s.stage }

type Admission struct {
	Request  RequestID
	Run      ports.RunID
	Row      uint64
	Versions Versions
}

type TargetChange struct {
	Landing     LandingBinding
	Admission   Admission
	TargetHead  ports.GitOID
	CheckoutID  string
	TaskRef     string
	TaskOldHead ports.GitOID
}

type LandingPreparation struct{ TargetChange }
type TargetUpdate struct{ TargetChange }

type SendRegistration struct {
	Admission  Admission
	Landing    LandingBinding
	Attempt    AttemptID
	TargetHead ports.GitOID
}

type SendClaim struct {
	SendRegistration
	AttemptRow uint64
}

type PublicationSkip struct {
	Admission Admission
	Landing   LandingBinding
	Head      ports.GitOID
	Outcome   Outcome
}

type RepairRequest struct {
	Admission  Admission
	Landing    LandingBinding
	Attempt    AttemptID
	TargetHead ports.GitOID
	Plan       ports.SHA256
	Round      int
}

func (Refusal) action() Action            { return Deny }
func (Waiting) action() Action            { return Wait }
func (Observing) action() Action          { return Watch }
func (ReplayResult) action() Action       { return Replay }
func (CheckoutSync) action() Action       { return SyncCheckout }
func (AttemptSettlement) action() Action  { return Settle }
func (SharedSettlement) action() Action   { return Settle }
func (PublicationSkip) action() Action    { return Skip }
func (LandingPreparation) action() Action { return PrepareLanding }
func (TargetUpdate) action() Action       { return UpdateTarget }
func (SendRegistration) action() Action   { return RegisterSend }
func (SendClaim) action() Action          { return ClaimAndStart }
func (RepairRequest) action() Action      { return Reaccept }

func (d Decision) recommend(step Step, reason Reason) Decision {
	d.step, d.reason = step, reason
	return d
}

func (d Decision) deny(reason Reason) Decision {
	return d.recommend(Refusal{}, reason)
}
