package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

type landingBinding struct {
	id           LandingID
	origin       RequestID
	run          ports.RunID
	row          uint64
	previous     ports.GitOID
	createTarget bool
}

func bindingOf(l Landing) landingBinding {
	return landingBinding{l.ID, l.Origin, l.Run, l.Row, l.Previous, l.CreateTarget}
}

// The prepared variant carries a proof that the target was untouched. The
// other variants can only be constructed with a witness to the original head.
type landingPhase interface{ landingPhase() }

type preparedLanding struct {
	landingBinding
	checkoutID string
}

type updatedLanding struct {
	landingBinding
	head     ports.GitOID
	checkout Checkout
	remote   ports.SHA256
}

type equivalentLanding struct{ updatedLanding }

func (preparedLanding) landingPhase()   {}
func (updatedLanding) landingPhase()    {}
func (equivalentLanding) landingPhase() {}

func checkLanding(l Landing) (landingPhase, Reason) {
	if l.Witness == Contradictory || l.Checkout.Proof == Contradictory ||
		l.State == Prepared && (l.Head != "" || l.Witness == Verified || l.Checkout.State != 0 || l.Checkout.Marker != "") ||
		l.State == Updated && l.Shape != Equivalent && l.Witness == Verified && l.CASNotApplied {
		return nil, EvidenceConflict
	}
	if !l.validRecord() {
		return nil, LandingUnverified
	}
	if l.beforeCAS() {
		return preparedLanding{bindingOf(l), l.Checkout.ID}, ""
	}
	if !l.witnessed() {
		return nil, LandingUnverified
	}
	result := updatedLanding{bindingOf(l), l.Head, l.Checkout, l.Remote}
	if l.Shape == Equivalent {
		return equivalentLanding{result}, ""
	}
	return result, ""
}

// Raw fields remain available for diagnostics when the landing has no
// checked phase, for example when a missing version leaves a readable head.
type observedLanding struct {
	fact  Landing
	phase landingPhase
	issue Reason
}

type landingHistory map[LandingID][]observedLanding

func (h landingHistory) add(row observedLanding) bool {
	id := row.fact.ID
	for _, prior := range h[id] {
		if prior.fact == row.fact {
			return false
		}
	}
	h[id] = append(h[id], row)
	return true
}

func (h landingHistory) beforeCAS(id LandingID) bool {
	for _, l := range h[id] {
		if _, prepared := l.phase.(preparedLanding); prepared {
			return true
		}
	}
	return false
}

type pendingCheckout struct {
	location   CheckoutLocation
	witnessed  bool
	requestRow uint64
}

func (h landingHistory) originOf(r RequestID) relationship {
	result := excluded
	for _, rows := range h {
		for _, row := range rows {
			l := row.fact
			switch requestRelation(l.Origin, r) {
			case related:
				if l.Proof == Verified && l.validRecord() {
					return related
				}
				result = possible
			case possible:
				result = possible
			}
		}
	}
	return result
}
