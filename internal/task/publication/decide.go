package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

const mainRef = "refs/heads/main"

// Decide returns a recommendation for one consistent sample. In particular,
// ClaimAndStart only permits an executor to compete for an atomic claim.
func Decide(f Facts, r Request) Decision {
	if !canReadBinding(f.Access, r.Request) {
		return Decision{reason: Unauthorized}
	}

	s := sample(f, r)
	d := Decision{protection: s.protection}
	switch {
	case s.keyConflict:
		return d.deny(RequestConflict)
	case s.keyed != nil && s.keyed.State == Archived &&
		(r.Intent != Recover || r.Request != s.keyed.ID || s.keyed.Cursor.Next == Done):
		return d.recommend(ReplayResult{s.keyed.ID, Outcome{parseTerminal(s.keyed.Result)}}, ArchivedResult)
	// A shared row can fail its binding checks while an attempt can still
	// account for an independently known outcome.
	case s.conflict || s.rowConflict && (s.pending != nil || s.settlement.cursor.Next != HostAttempt):
		return d.deny(EvidenceConflict)
	case r.Unsupported || r.Intent < Observe || r.Intent > Publish ||
		(r.Intent != Observe && !r.Request.valid()) ||
		(r.Intent == Publish && !r.Mode.valid()):
		return d.deny(Unsupported)
	case s.oldWriter:
		return d.recommend(s.wait(r, OutstandingWriter), OutstandingWriter)
	case s.pending != nil:
		return checkoutDecision(f, r, d, s)
	case r.Intent == Observe:
		if s.settlement.cursor.Next != 0 && s.settlement.request.Actor == r.Request.Actor {
			return d.recommend(Observing{Evidence: s.settlement.location(), Outcome: Outcome{s.settlement.outcome}}, OriginalOutcome)
		}
		if s.unknown || s.otherWork {
			wait := s.wait(r, EvidenceUnknown)
			return d.recommend(Observing{Evidence: wait.Evidence, Checkout: wait.Checkout}, EvidenceUnknown)
		}
		return d.recommend(Observing{}, ObservationOnly)
	case s.settlement.cursor.Next != 0:
		return settleDecision(f, d, s.settlement)
	case r.Intent == Recover:
		if s.unknown || s.otherWork {
			wait := s.wait(r, EvidenceUnknown)
			if !f.Current.Exclusive && (wait.Evidence.Needs == AdmissionPhase ||
				s.unresolved != nil && s.unresolved.unclaimed() && s.unresolved.protocol == Fenced) {
				wait.Evidence.Absence |= MissingExclusion
			}
			return d.recommend(wait, EvidenceUnknown)
		}
		return d.recommend(Observing{}, NoRecovery)
	case s.keyed != nil && (!r.Continue || s.keyed.ID != r.Request):
		return d.recommend(s.wait(r, ReconcileOriginal), ReconcileOriginal)
	case s.planConflict:
		return d.deny(EvidenceConflict)
	case s.otherWork || s.unknown:
		return d.recommend(s.wait(r, EvidenceUnknown), EvidenceUnknown)
	default:
		return newEffect(f, r, s, d)
	}
}

func (s snapshot) wait(r Request, reason Reason) Waiting {
	wait := Waiting{Evidence: EvidenceLocation{Request: r.Request}}
	e := &wait.Evidence
	switch {
	case s.unresolved != nil:
		*e = s.unresolved.order().location()
		e.Needs = BoundAttemptOutcome
		if e.Stage > HostAttempt && e.Stage < Done {
			e.Needs = SharedRowOutcome
		}
	case s.pending != nil && s.pending.location.Landing.Origin.Actor == r.Request.Actor:
		wait.Checkout = s.pending.location
	case s.original != nil:
		record := s.original
		e.Request, e.Stage, e.Row = record.ID, record.Cursor.Next, record.Cursor.Version
		switch record.State {
		case Reservation:
			e.Absence, e.Needs = record.MissingSend.gaps(), OriginalState
		case Admitted:
			e.Needs = OriginalState
			if record.Phase != InProgress {
				e.Absence, e.Needs = record.MissingStart.gaps(), AdmissionPhase
			}
		case Archived:
			e.Needs = SharedRowOutcome
		}
	}
	if reason == OutstandingWriter {
		e.Needs = WriterFence
	} else if e.Needs == "" {
		e.Needs = CompleteSnapshot
	}
	return wait
}

func (s settlement) location() EvidenceLocation {
	return EvidenceLocation{Request: s.request, Attempt: s.attempt, Stage: s.cursor.Next, Row: s.cursor.Version}
}

func currentVersions(c Current) bool {
	return c.Task > 0 && c.Control > 0 && c.Lease > 0 && c.Holder.valid()
}

func canReadBinding(a Access, id RequestID) bool {
	return id.Scope.valid() && a.Scope == id.Scope && a.Actor != "" && a.Actor == id.Actor &&
		a.ReadRepository && a.ReadRequest && a.ObserveBinding
}

func writeAccess(f Facts, id RequestID) bool {
	a := f.Access
	return a.WriteTask && a.WriteRepository &&
		(id.Command == "" && f.Current.Holder.Node == (ports.NodeBinding{}) || a.WriteNode)
}

func checkoutLocation(l Landing) CheckoutLocation {
	return CheckoutLocation{bindingOf(l).export(), l.Head, l.Checkout}
}

func checkoutDecision(f Facts, r Request, d Decision, s snapshot) Decision {
	pending := s.pending
	original := pending.location
	var checkout CheckoutLocation
	if original.Landing.Origin.Actor == r.Request.Actor || f.Access.Settle {
		checkout = original
	}
	deny := func(reason Reason) Decision { return d.recommend(Refusal{Checkout: checkout}, reason) }
	switch {
	case original.State.Overlap:
		return deny(CheckoutConflict)
	case r.Intent == Observe:
		return d.recommend(Observing{Checkout: checkout}, CheckoutNeedsSync)
	case r.Intent != Recover || r.Request != original.Landing.Origin:
		return deny(CheckoutNeedsSync)
	case !writeAccess(f, original.Landing.Origin):
		return deny(Unauthorized)
	case !currentVersions(f.Current) || !f.Current.Exclusive || f.Inventory != Verified ||
		original.State.LockOwner != f.Current.Holder || f.CheckoutID != original.State.ID || d.Protection().CheckoutBusy:
		return deny(CurrentAuthority)
	case s.unknown || !pending.witnessed || original.State.Proof != Verified || !original.State.bound() || original.State.Marker == "":
		return deny(LandingUnverified)
	default:
		return d.recommend(CheckoutSync{checkout, pending.requestRow, f.Current.Versions}, CheckoutNeedsSync)
	}
}

func settleDecision(f Facts, d Decision, s settlement) Decision {
	if !f.Access.Settle {
		return d.deny(Unauthorized)
	}
	if f.Inventory != Verified || !currentVersions(f.Current) || s.cursor.Owner != f.Current.Holder {
		return d.deny(CurrentAuthority)
	}
	if s.cursor.Next == HostAttempt {
		return d.recommend(AttemptSettlement{s.attempt, s.cursor.Version, f.Current.Versions, Outcome{s.outcome}}, OriginalOutcome)
	}
	return d.recommend(SharedSettlement{s.request, s.landing.export(), s.head, s.attempt,
		s.cursor.Next, s.cursor.Version, f.Current.Versions, Outcome{s.outcome}}, OriginalOutcome)
}
