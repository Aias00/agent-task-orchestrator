package publication

import (
	"math/bits"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type sendSource uint8

const (
	registration sendSource = 1 << iota
	retainedReceipt
	archiveBinding
)

// Each source keeps its own claims. In particular, a request archive can
// constrain inference without supplying a receipt for a host attempt.
type sendEvidence struct {
	sources      sendSource
	receipts     terminalSet
	archives     terminalSet
	closed       terminal
	contradicted bool
	witnessed    bool
	unknownRead  bool
}

type terminalSet uint16

func (s terminalSet) exact() terminal {
	if bits.OnesCount16(uint16(s)) == 1 {
		return terminal(bits.TrailingZeros16(uint16(s)))
	}
	return 0
}

func (e sendEvidence) terminalKnown() bool {
	return e.receipts.exact() != 0 || e.archives.exact() != 0 || e.closed != 0
}

type sendProgress struct {
	evidence        sendFacts
	possible        sendFacts
	ambiguous       bool
	unresolved      bool
	differentOrigin bool
	latest          *checkedAttempt
	outstanding     int
	sharedStages    uint8
	shared          settlement
}

func (p sendProgress) hasSend() bool { return len(p.evidence) != 0 }

func (p sendProgress) confirmsNoSend() bool {
	if p.sharedUncertain() {
		return false
	}
	const onlyUnsent = 1 << landedUnsent
	for _, fact := range p.evidence {
		if !fact.terminalKnown() || (fact.receipts|fact.archives)&^onlyUnsent != 0 ||
			fact.closed != 0 && fact.closed != landedUnsent {
			return false
		}
	}
	return true
}

func (p sendProgress) sharedUncertain() bool {
	return p.ambiguous || len(p.possible) != 0 || p.unresolved
}

func (p sendProgress) laterThan(id AttemptID) bool {
	for seen := range p.evidence {
		if seen.Sequence > id.Sequence {
			return true
		}
	}
	return false
}

func (p sendProgress) otherThan(id AttemptID) bool {
	for seen := range p.evidence {
		if seen != id {
			return true
		}
	}
	return false
}

func (p sendProgress) retainedAtOrAfter(seq uint64) bool {
	for id, fact := range p.evidence {
		if fact.sources&(retainedReceipt|archiveBinding) != 0 && id.Sequence >= seq {
			return true
		}
	}
	return false
}

type sendHistory map[requestSlot]*sendProgress

func (h sendHistory) forRequest(id RequestID) *sendProgress {
	slot := slotOf(id)
	if h[slot] == nil {
		h[slot] = &sendProgress{evidence: make(sendFacts), possible: make(sendFacts)}
	}
	return h[slot]
}

type sendFacts map[AttemptID]sendEvidence

func (h sendFacts) add(id AttemptID, proof Quality, source sendSource, outcome terminal) {
	fact := h[id]
	fact.sources |= source
	fact.contradicted = fact.contradicted || proof == Contradictory
	fact.witnessed = fact.witnessed || proof == Verified && (source != retainedReceipt || outcome != 0)
	fact.unknownRead = fact.unknownRead || source == retainedReceipt && outcome == 0
	if outcome != 0 {
		switch source {
		case retainedReceipt:
			fact.receipts |= 1 << outcome
		case archiveBinding:
			fact.archives |= 1 << outcome
		}
	}
	h[id] = fact
}

func (s *snapshot) mergeSends(f Facts, r Request, facts sendFacts,
	known map[RequestID]struct{}, landings landingHistory, deliveries deliveryBindings,
	bindRequest func(RequestID)) sendHistory {
	history := make(sendHistory)
	scope := r.Request.Scope
	for id, fact := range facts {
		relation, conflict := scopeRelation(scope, id.Request.Scope, id.Delivery.Scope)
		if relation == excluded {
			continue
		}
		s.conflict = s.conflict || conflict || fact.contradicted
		deliveries.add(id.Delivery, !id.Delivery.valid())
		exact := relation == related && id.valid()
		for request := range known {
			if omitsRequestBinding(id.Request, request) {
				exact = false
				break
			}
		}
		if !exact {
			for request := range known {
				if requestRelation(id.Request, request) != excluded {
					history.forRequest(request).possible[id] = fact
					s.unknown, s.protection.TaskBusy = true, true
				}
			}
			if fact.receipts.exact() != 0 && id.Delivery.valid() && !fact.unknownRead {
				s.guardLandingAbsence(f.Plan, id.Delivery.LandingID, landings)
			} else {
				// A detached receipt can retain task protection even when no
				// current plan or complete request can identify its attempt.
				if fact.sources&retainedReceipt != 0 {
					s.protection.TaskBusy = true
					deliveries.retainUnresolved(id.Delivery.LandingID)
				}
				s.guardUnresolvedDelivery(f.Plan, r.Request, id, landings)
			}
			continue
		}
		bindRequest(id.Request)
		p := history.forRequest(id.Request)
		p.differentOrigin = p.differentOrigin || id.Delivery.LandingID != f.Plan.Landing
		for otherID, other := range p.evidence {
			if id != otherID && id.Sequence == otherID.Sequence {
				// An archive can disagree with an independently writable attempt.
				s.rowConflict = s.rowConflict || (fact.sources|other.sources)&archiveBinding != 0
				s.conflict = s.conflict || fact.sources&^archiveBinding != 0 && other.sources&^archiveBinding != 0
			}
		}
		if fact.receipts != 0 && fact.receipts.exact() == 0 {
			s.conflict = true
		}
		if fact.archives != 0 {
			archive := fact.archives.exact()
			s.rowConflict = s.rowConflict || archive == 0 || archive.disputes(fact.receipts.exact())
		}
		p.evidence[id] = fact
		if fact.witnessed {
			s.witnessLanding(f.Plan, id.Delivery.LandingID, landings)
			if id == f.Plan.NextAttempt && f.Plan.MissingAttempt.disputesRecord() {
				s.planConflict, s.protection.TaskBusy = true, true
			}
		}
	}
	return history
}

// An incomplete read of an exact attempt can be resolved by another source
// for that attempt. A later attempt's result cannot resolve an earlier one.
func (s *snapshot) finishSends(f Facts, r Request, history sendHistory, landings landingHistory, deliveries deliveryBindings) {
	for _, sends := range history {
		for id, fact := range sends.evidence {
			if fact.terminalKnown() || fact.sources&(retainedReceipt|archiveBinding) == 0 {
				continue
			}
			sends.unresolved, s.protection.TaskBusy = true, true
			deliveries.retainUnresolved(id.Delivery.LandingID)
			// Pending checkout recovery has its own landing-scoped check.
			if r.Intent != Publish && requestRelation(id.Request, r.Request) != excluded ||
				s.pending == nil && !f.Plan.Landing.valid() {
				s.unknown = true
			}
			s.guardUnresolvedDelivery(f.Plan, r.Request, id, landings)
		}
	}
}

type relationship uint8

const (
	possible relationship = iota
	related
	excluded
)

// A partial binding is still relevant when another binding names this task.
// Conflicting task bindings are kept for diagnosis and protection.
func scopeRelation(scope Scope, bindings ...Scope) (relationship, bool) {
	match, foreign, complete := false, false, true
	for _, bound := range bindings {
		match = match || bound.Task == scope.Task
		foreign = foreign || contract.ValidID(string(bound.Task), "task") && bound.Task != scope.Task ||
			differs(bound.Repository, scope.Repository)
		complete = complete && bound == scope
	}
	switch {
	case complete:
		return related, false
	case match:
		return possible, foreign
	case foreign:
		return excluded, false
	default:
		return possible, false
	}
}

func differs[T ~string](a, b T) bool { return a != "" && b != "" && a != b }

// ID and key find candidates. Neither supplies fields missing from a
// historical request. Competing values in the same slot remain relevant.
func requestRelation(sampled, known RequestID) relationship {
	scope, _ := scopeRelation(known.Scope, sampled.Scope)
	sameSlot := sampled.ID != "" && sampled.ID == known.ID
	sameKey := sampled.Key != "" && sampled.Key == known.Key
	otherRequest := !sameSlot && !sameKey && (differs(sampled.ID, known.ID) || differs(sampled.Key, known.Key))
	if scope == excluded || differs(sampled.Actor, known.Actor) || otherRequest {
		return excluded
	}
	if sampled == known {
		return related
	}
	return possible
}

func omitsRequestBinding(sampled, known RequestID) bool {
	return sameRequestSlot(sampled, known) &&
		(sampled.Key == "" && known.Key != "" || sampled.Command == "" && known.Command != "")
}

func landingRelation(sampled, known LandingID) relationship {
	if taskDiffers(sampled.Task, known.Task) || differs(sampled.Repository, known.Repository) ||
		knownDifference(sampled.Product, known.Product, contract.ValidProduct) ||
		knownDifference(sampled.Ref, known.Ref, validRef) ||
		knownDifference(sampled.Candidate, known.Candidate, contract.ValidOID) ||
		knownDifference(sampled.Spec, known.Spec, contract.ValidSHA) ||
		knownDifference(sampled.Base, known.Base, contract.ValidOID) ||
		knownDifference(sampled.AcceptanceRun, known.AcceptanceRun, validRun) ||
		knownDifference(sampled.Tree, known.Tree, contract.ValidOID) ||
		sampled.Input.valid() && known.Input.valid() && sampled.Input != known.Input {
		return excluded
	}
	if sampled == known {
		return related
	}
	return possible
}

func taskDiffers(a, b ports.TaskID) bool {
	return knownDifference(a, b, func(id ports.TaskID) bool { return contract.ValidID(string(id), "task") })
}

func knownDifference[T comparable](a, b T, valid func(T) bool) bool {
	return a != b && valid(a) && valid(b)
}

func (s *snapshot) guardUnresolvedDelivery(p Plan, request RequestID, id AttemptID, landings landingHistory) {
	// Another request can still hold the same delivery. Within the current
	// request the send history itself tracks the uncertain attempt.
	if p.Landing.valid() && requestRelation(id.Request, request) == excluded &&
		landingRelation(id.Delivery.LandingID, p.Landing) != excluded {
		s.unknown, s.protection.TaskBusy = true, true
	}
	s.guardLandingAbsence(p, id.Delivery.LandingID, landings)
}

func (s *snapshot) guardLandingAbsence(p Plan, id LandingID, landings landingHistory) {
	if (p.MissingLanding.disputesRecord() || landings.beforeCAS(p.Landing)) &&
		p.Landing.valid() && landingRelation(id, p.Landing) != excluded {
		s.unknown, s.protection.TaskBusy = true, true
	}
}

// Receipts are collected independently from the carrier, even if that row is
// missing a binding or belongs to another task. Identical row copies merge.
func (s *snapshot) collectAttempts(f Facts, scope Scope, facts sendFacts,
	noteRequest func(RequestID)) []Attempt {
	var rows []Attempt
	slots := make(map[attemptSlot]attemptRow)
	seen := make(map[attemptRow]struct{})
	addReceipt := func(receipt Receipt) {
		if receipt.Proof != Missing {
			facts.add(receipt.ID, receipt.Proof, retainedReceipt, receipt.terminal())
		}
	}
	for _, receipt := range f.Receipts {
		addReceipt(receipt)
	}
	for _, row := range f.Attempts {
		for _, receipt := range row.Receipts {
			addReceipt(receipt)
		}
		row.Receipts = nil
		relation, conflict := scopeRelation(scope, row.ID.Request.Scope, row.ID.Delivery.Scope)
		if relation != excluded {
			facts.add(row.ID, row.Proof, registration, 0)
		}
		if !s.recordScope(relation, conflict, row.Writer) {
			continue
		}
		noteRequest(row.ID.Request)
		slot := attemptSlot{slotOf(row.ID.Request), row.ID.Sequence}
		value := attemptRow{row.ID, row.Proof, row.Protocol, row.State, row.Writer, row.Cursor, row.Result, row.Observation}
		if previous, found := slots[slot]; found && previous != value {
			s.conflict = true
		}
		if _, found := seen[value]; found {
			continue
		}
		slots[slot], seen[value] = value, struct{}{}
		rows = append(rows, row)
	}
	return rows
}

// The mutable receipt carrier is intentionally absent from row equality.
type attemptRow struct {
	id          AttemptID
	proof       Quality
	protocol    Protocol
	state       AttemptState
	writer      Writer
	cursor      Cursor
	result      Result
	observation RemoteObservation
}
