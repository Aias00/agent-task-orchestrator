package publication

type attemptPhase interface{ attemptPhase() }

type unclaimedAttempt struct{}
type claimedAttempt struct{}
type closedAttempt struct{ outcome terminal }

func (unclaimedAttempt) attemptPhase() {}
func (claimedAttempt) attemptPhase()   {}
func (closedAttempt) attemptPhase()    {}

type checkedAttempt struct {
	id       AttemptID
	protocol Protocol
	cursor   Cursor
	writer   Writer
	phase    attemptPhase
}

func (a checkedAttempt) order() settlement {
	return settlement{request: a.id.Request, attempt: a.id, cursor: a.cursor}
}

func checkAttempt(a Attempt, receipt terminal, ambiguous bool) (checkedAttempt, terminal, Reason) {
	if a.State != Closed && a.Result != (Result{}) {
		return checkedAttempt{}, 0, EvidenceConflict
	}
	result := receipt
	var phase attemptPhase
	switch a.State {
	case Unclaimed:
		if result != 0 && result != landedUnsent {
			return checkedAttempt{}, 0, EvidenceConflict
		}
		if result == 0 && ambiguous {
			return checkedAttempt{}, 0, EvidenceUnknown
		}
		phase = unclaimedAttempt{}
	case Claimed:
		phase = claimedAttempt{}
	case Closed:
		result = parseTerminal(a.Result)
		if result == 0 || result == unsent || result == emptyUnsent {
			return checkedAttempt{}, 0, EvidenceUnknown
		}
		if result.disputes(receipt) {
			return checkedAttempt{}, 0, EvidenceConflict
		}
		if a.Protocol == Legacy && result >= rejectedOther && receipt != result {
			return checkedAttempt{}, 0, EvidenceUnknown
		}
		phase = closedAttempt{result}
	}
	o := a.Observation
	if o.Proof == Contradictory || o.Proof == Verified &&
		(landingRelation(o.Delivery.LandingID, a.ID.Delivery.LandingID) == excluded ||
			deliveryDiffers(o.Delivery, a.ID.Delivery)) {
		return checkedAttempt{}, 0, EvidenceConflict
	}
	if result == 0 {
		exact := o.Proof == Verified && o.Delivery == a.ID.Delivery
		absent := o == (RemoteObservation{}) || o == (RemoteObservation{Proof: Missing})
		if a.State == Unclaimed && !absent && (!exact || o.State > RemoteDoesNotContain ||
			o.State == RemoteContains && !o.StableHistory) {
			return checkedAttempt{}, 0, EvidenceUnknown
		}
		if exact && o.StableHistory && o.State == RemoteContains &&
			(a.State == Claimed || a.State == Unclaimed && a.Protocol == Fenced) {
			result = satisfied
		}
	}
	return checkedAttempt{a.ID, a.Protocol, a.Cursor, a.Writer, phase}, result, ""
}

func (a checkedAttempt) unclaimed() bool {
	_, ok := a.phase.(unclaimedAttempt)
	return ok
}
