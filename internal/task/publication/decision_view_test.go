package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// Project the returned step for the original scenario assertions. All writable
// fields in this view come from the action-specific payload.
type decisionView struct {
	Action         Action
	Reason         Reason
	Protection     Protection
	Versions       Versions
	Request        RequestID
	Origin         RequestID
	Attempt        AttemptID
	Landing        LandingID
	Previous       ports.GitOID
	Head           ports.GitOID
	TargetHead     ports.GitOID
	Run            ports.RunID
	OriginRun      ports.RunID
	TaskExpected   ports.GitOID
	CreateTarget   bool
	Checkout       Checkout
	Row            uint64
	LandingRow     uint64
	RequestRow     uint64
	Stage          Stage
	Result         Result
	RepairPlan     ports.SHA256
	NextRound      int
	MissingAbsence AbsenceGap
	Needs          EvidenceNeeded
}

func inspectDecision(f Facts, r Request) decisionView { return inspect(Decide(f, r)) }

func inspect(d Decision) decisionView {
	v := decisionView{Action: d.Action(), Reason: d.Reason(), Protection: d.Protection()}
	bindLanding := func(l LandingBinding) {
		v.Landing, v.Origin, v.OriginRun, v.LandingRow = l.ID, l.Origin, l.Run, l.Row
		v.Previous, v.CreateTarget = l.Previous, l.CreateTarget
	}
	bindCheckout := func(c CheckoutLocation) {
		bindLanding(c.Landing)
		v.Request, v.Run, v.Row, v.Checkout, v.Head = c.Landing.Origin, c.Landing.Run, c.Landing.Row, c.State, c.Head
	}
	bindAdmission := func(a Admission) {
		v.Request, v.Run, v.Row, v.RequestRow, v.Versions = a.Request, a.Run, a.Row, a.Row, a.Versions
	}
	bindTarget := func(t TargetChange) {
		bindLanding(t.Landing)
		bindAdmission(t.Admission)
		v.TargetHead, v.TaskExpected, v.Checkout.ID = t.TargetHead, t.TaskOldHead, t.CheckoutID
		if t.Landing.Row != 0 {
			v.Row = t.Landing.Row
		}
	}
	bindEvidence := func(e EvidenceLocation) {
		v.Request, v.Attempt, v.Stage, v.Row, v.MissingAbsence, v.Needs = e.Request, e.Attempt, e.Stage, e.Row, e.Absence, e.Needs
		if e.Attempt != (AttemptID{}) {
			v.Landing, v.Head, v.Run = e.Attempt.Delivery.LandingID, e.Attempt.Delivery.Head, e.Attempt.Run
		}
	}
	bindSend := func(s SendRegistration) {
		bindLanding(s.Landing)
		bindAdmission(s.Admission)
		v.Attempt, v.Head, v.TargetHead = s.Attempt, s.Attempt.Delivery.Head, s.TargetHead
	}
	switch s := d.Step().(type) {
	case Refusal:
		bindCheckout(s.Checkout)
		v.MissingAbsence = s.Absence
	case Waiting:
		bindCheckout(s.Checkout)
		bindEvidence(s.Evidence)
	case Observing:
		bindEvidence(s.Evidence)
		if s.Checkout != (CheckoutLocation{}) {
			bindCheckout(s.Checkout)
		}
		v.RepairPlan = s.RepairPlan
		v.Result, _ = s.Outcome.Result()
	case ReplayResult:
		v.Request = s.Request
		v.Result, _ = s.Outcome.Result()
	case CheckoutSync:
		bindCheckout(s.Checkout)
		v.Versions, v.RequestRow = s.Versions, s.RequestRow
	case AttemptSettlement:
		bindEvidence(EvidenceLocation{Request: s.Attempt.Request, Attempt: s.Attempt, Stage: HostAttempt, Row: s.Row})
		v.Versions = s.Versions
		v.Result, _ = s.Outcome.Result()
	case SharedSettlement:
		bindLanding(s.Landing)
		v.Head = s.Head
		bindEvidence(EvidenceLocation{Request: s.Request, Attempt: s.Attempt, Stage: s.Stage(), Row: s.Row})
		v.Versions = s.Versions
		v.Result, _ = s.Outcome.Result()
	case PublicationSkip:
		bindLanding(s.Landing)
		v.Head = s.Head
		bindAdmission(s.Admission)
		v.Result, _ = s.Outcome.Result()
	case LandingPreparation:
		bindTarget(s.TargetChange)
	case TargetUpdate:
		bindTarget(s.TargetChange)
	case SendRegistration:
		bindSend(s)
	case SendClaim:
		bindSend(s.SendRegistration)
		v.Row, v.Stage = s.AttemptRow, HostAttempt
	case RepairRequest:
		bindLanding(s.Landing)
		bindAdmission(s.Admission)
		v.Attempt, v.Head, v.TargetHead, v.RepairPlan, v.NextRound = s.Attempt, s.Attempt.Delivery.Head, s.TargetHead, s.Plan, s.Round
	}
	return v
}
