package publication

import (
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func newEffect(f Facts, r Request, s snapshot, d Decision) Decision {
	p, c := f.Plan, f.Current
	switch {
	case !writeAccess(f, r.Request):
		return d.deny(Unauthorized)
	case c.Stop:
		return d.deny(StopRequested)
	case d.Protection().CheckoutBusy:
		return d.recommend(s.wait(r, SharedCheckout), SharedCheckout)
	case p.TaskRef.Proof == Contradictory || p.Acceptance.Proof == Contradictory ||
		p.Checkout == Contradictory || p.History == Contradictory ||
		p.Preflight.Proof == Contradictory || p.Repair.Continuation == Contradictory:
		return d.deny(EvidenceConflict)
	case !currentVersions(c) || !c.Exclusive || !c.FencedProtocol ||
		!validRun(c.Run) || c.Run != p.Run || c.Holder != p.Owner ||
		s.admitted == nil || s.admitted.Cursor.Owner != c.Holder ||
		(r.Request.Key != "" && !r.Continue):
		return d.deny(CurrentAuthority)
	case !s.admitted.Mode.valid() || s.admitted.Mode != r.Mode:
		return d.deny(ModeUnverified)
	case !p.Landing.valid() || p.Landing.Scope != r.Request.Scope ||
		!p.Landing.Artifact.validCandidateRef(p.TaskRef.Ref) || p.TaskRef.Ref == p.Landing.Ref || !contract.ValidOID(p.TaskRef.Expected) ||
		p.TaskRef.Proof != Verified || !validProtocol(p.TaskRef.Protocol) ||
		p.TaskRef.Artifact != p.Landing.Artifact || p.TaskRef.Commit != p.Landing.Candidate:
		return d.deny(AcceptanceRequired)
	case !c.Input.valid() || !p.Landing.Input.valid() || c.Input != p.Landing.Input:
		return d.deny(CurrentInput)
	case p.Acceptance.Proof != Verified || p.Acceptance.Artifact != p.Landing.Artifact:
		return d.deny(AcceptanceRequired)
	case p.Checkout != Verified || p.CheckoutID == "" || p.CheckoutID != f.CheckoutID:
		return d.deny(LandingUnverified)
	case s.priorTarget && (!s.fallback || p.Landing.Ref != mainRef || !p.FallbackToMain):
		return d.deny(LandingUnverified)
	}

	admission := Admission{r.Request, p.Run, s.admitted.Cursor.Version, c.Versions}
	target := TargetChange{
		Admission: admission, Landing: LandingBinding{ID: p.Landing, Previous: p.Previous, CreateTarget: p.CreateTarget},
		TargetHead: p.TargetHead, CheckoutID: p.CheckoutID, TaskRef: p.TaskRef.Ref, TaskOldHead: p.TaskRef.Expected,
	}
	if p.Empty {
		_, prepared := s.landing.(preparedLanding)
		if prepared || s.landingSeen && s.landing == nil || s.sends.hasSend() {
			return d.deny(EvidenceConflict)
		}
		return d.recommend(PublicationSkip{admission, target.Landing, "", Outcome{emptyUnsent}}, EmptyProduct)
	}
	switch l := s.landing.(type) {
	case preparedLanding:
		return updateTarget(p, d, target, l)
	case equivalentLanding:
		if s.sends.hasSend() {
			return d.deny(EvidenceConflict)
		}
		return d.recommend(PublicationSkip{admission, l.landingBinding.export(), l.head, Outcome{emptyUnsent}}, EmptyProduct)
	case updatedLanding:
		return afterLanding(f, s, d, admission, l)
	default:
		if s.landingSeen {
			return d.recommend(s.wait(r, AbsenceUnproven), AbsenceUnproven)
		}
		return prepareLanding(p, s, d, target)
	}
}

func afterLanding(f Facts, s snapshot, d Decision, a Admission, l updatedLanding) Decision {
	p := f.Plan
	if s.admitted.Mode == LocalOnly {
		if !s.sends.confirmsNoSend() {
			return d.deny(EvidenceConflict)
		}
		return d.recommend(PublicationSkip{a, l.landingBinding.export(), l.head, Outcome{landedUnsent}}, LandedLocally)
	}
	if !p.validDeliveryTarget(l.head) {
		return d.deny(TargetUnverified)
	}
	if s.deliveryDrift || l.remote != "" && p.Preflight.Delivery.Remote != l.remote {
		return d.deny(RemoteUnverified)
	}
	if p.Repair.Rejection != (AttemptID{}) {
		return remoteRepair(p, s, d, a, l)
	}
	return nextSend(f, s, d, a, l)
}

func prepareLanding(p Plan, s snapshot, d Decision, target TargetChange) Decision {
	switch {
	case s.attempt != nil || p.MissingLanding.Record == Contradictory:
		return d.deny(EvidenceConflict)
	case !p.MissingLanding.proves():
		return d.recommend(Refusal{Absence: p.MissingLanding.gaps()}, AbsenceUnproven)
	case !p.validTarget():
		return d.deny(TargetUnverified)
	case p.Target == TargetAdvanced && !p.CreateTarget:
		return repair(p.Repair, d, RepairRequest{Admission: target.Admission, Landing: target.Landing, TargetHead: target.TargetHead}, TargetMoved)
	case p.Target != TargetExpected:
		return d.deny(TargetUnverified)
	default:
		return d.recommend(LandingPreparation{target}, NewLanding)
	}
}

func updateTarget(p Plan, d Decision, target TargetChange, l preparedLanding) Decision {
	target.Landing = l.landingBinding.export()
	switch {
	case l.origin != target.Admission.Request || l.run != p.Run || l.previous != p.Previous ||
		l.createTarget != p.CreateTarget || l.checkoutID != p.CheckoutID:
		return d.deny(EvidenceConflict)
	case !p.validTarget():
		return d.deny(TargetUnverified)
	case p.Target == TargetAdvanced && !p.CreateTarget:
		return repair(p.Repair, d, RepairRequest{Admission: target.Admission, Landing: target.Landing, TargetHead: target.TargetHead}, TargetMoved)
	case p.Target == TargetExpected:
		return d.recommend(TargetUpdate{target}, PreparedLanding)
	default:
		return d.deny(TargetUnverified)
	}
}

func (p Plan) validTarget() bool {
	if !contract.ValidOID(p.Previous) || p.History != Verified {
		return false
	}
	if p.CreateTarget {
		return p.CreateAuthorized && p.Target == TargetExpected && p.TargetHead == ""
	}
	switch p.Target {
	case TargetExpected:
		return p.TargetHead == p.Previous
	case TargetAdvanced:
		return contract.ValidOID(p.TargetHead) && p.TargetHead != p.Previous
	default:
		return false
	}
}

func (p Plan) validDeliveryTarget(head ports.GitOID) bool {
	if p.History != Verified || p.TargetWitness != head || !contract.ValidOID(p.TargetHead) {
		return false
	}
	switch p.Target {
	case TargetLanded:
		return p.TargetHead == head
	case TargetContainsLanding:
		return p.TargetHead != head
	default:
		return false
	}
}

func remoteRepair(p Plan, s snapshot, d Decision, admission Admission, l updatedLanding) Decision {
	a := s.repairAttempt
	if a == nil {
		return d.deny(RepairAdmission)
	}
	closed, ok := a.phase.(closedAttempt)
	if !ok || a.protocol != Fenced || a.cursor.Next != Done ||
		a.id.Request != admission.Request || a.id.Run != admission.Run ||
		a.id.Delivery != p.Preflight.Delivery || a.id.Delivery.LandingID != l.id ||
		a.id.Delivery.Head != l.head || s.sends.sharedUncertain() || s.sends.laterThan(a.id) ||
		(closed.outcome != rejectedNonFastForward && closed.outcome != rejectedFetchFirst) ||
		p.History != Verified || p.Preflight.Proof != Verified || p.Preflight.State != PreflightRepairableAdvance ||
		!contract.ValidOID(p.Preflight.Head) || p.Preflight.Head == l.head {
		return d.deny(RepairAdmission)
	}
	return repair(p.Repair, d, RepairRequest{
		Admission: admission, Landing: l.landingBinding.export(), Attempt: a.id, TargetHead: p.Preflight.Head,
	}, ExactRejection)
}

func repair(p Repair, d Decision, step RepairRequest, reason Reason) Decision {
	switch {
	case !p.Automatic || p.Continuation != Verified || !contract.ValidSHA(p.Plan) || p.Round < 0 ||
		p.Landing != step.Landing.ID:
		return d.deny(RepairAdmission)
	case p.Replayed:
		return d.recommend(Observing{RepairPlan: p.Plan}, RepairRecorded)
	case p.Round >= min(3, max(1, p.MaxAttempts)):
		return d.deny(RepairBudget)
	default:
		step.Plan, step.Round = p.Plan, p.Round+1
		return d.recommend(step, reason)
	}
}

func nextSend(f Facts, s snapshot, d Decision, admission Admission, l updatedLanding) Decision {
	p := f.Plan
	id := p.NextAttempt
	pf := p.Preflight
	if !id.valid() || id.Delivery != pf.Delivery || id.Delivery.LandingID != l.id ||
		id.Delivery.Head != l.head || id.Request != admission.Request || id.Run != admission.Run ||
		id.Holder != f.Current.Holder || pf.Proof != Verified {
		return d.deny(RemoteUnverified)
	}
	if s.sends.laterThan(id) {
		return d.deny(EvidenceConflict)
	}
	// An earlier attempt requires reconciliation under this admission.
	if s.sends.otherThan(id) || s.attempt == nil && s.sends.hasSend() {
		return d.recommend(s.wait(Request{Request: admission.Request}, ReconcileOriginal), ReconcileOriginal)
	}
	if pf.State == PreflightSatisfied && s.attempt == nil {
		return d.recommend(PublicationSkip{admission, l.landingBinding.export(), l.head, Outcome{satisfied}}, RemoteAlreadyMet)
	}
	if pf.State != PreflightPassed {
		return d.deny(RemoteUnverified)
	}
	step := SendRegistration{admission, l.landingBinding.export(), id, p.TargetHead}
	if s.attempt == nil {
		if !p.MissingAttempt.proves() {
			if p.MissingAttempt.Record == Contradictory {
				return d.deny(EvidenceConflict)
			}
			return d.recommend(Refusal{Absence: p.MissingAttempt.gaps()}, AbsenceUnproven)
		}
		return d.recommend(step, NewAttempt)
	}
	a := s.attempt
	if !a.unclaimed() || a.protocol != Fenced || a.cursor.Owner != f.Current.Holder {
		return d.recommend(s.wait(Request{Request: admission.Request}, ReconcileOriginal), ReconcileOriginal)
	}
	return d.recommend(SendClaim{step, a.cursor.Version}, UnclaimedAttempt)
}
