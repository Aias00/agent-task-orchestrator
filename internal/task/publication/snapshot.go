package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

type snapshot struct {
	protection   Protection
	conflict     bool
	rowConflict  bool
	planConflict bool
	unknown      bool
	oldWriter    bool
	pending      *pendingCheckout
	landing      landingPhase
	landingSeen  bool
	fallback     bool
	priorTarget  bool
	otherWork    bool
	otherLanding bool

	admitted      *RequestRecord
	keyed         *RequestRecord
	keyConflict   bool
	attempt       *checkedAttempt
	unresolved    *checkedAttempt
	original      *RequestRecord
	repairAttempt *checkedAttempt
	sends         *sendProgress
	deliveryDrift bool
	settlement    settlement
}

func sample(f Facts, r Request) snapshot {
	var s snapshot
	scope := r.Request.Scope
	s.protection.TaskBusy = f.Inventory != Verified
	s.conflict = f.Inventory == Contradictory
	s.unknown = f.Inventory != Verified
	bindings := make(map[requestSlot]RequestID)
	knownRequests := make(map[RequestID]struct{})
	keys := make(map[requestKey]RequestID)
	bindRequest := func(id RequestID) {
		if !id.valid() || id.Scope != scope {
			return
		}
		slot := slotOf(id)
		if prior, found := bindings[slot]; found && prior != id {
			s.conflict, s.protection.TaskBusy = true, true
		}
		bindings[slot] = id
		if id.Key != "" {
			key := requestKey{actor: id.Actor, key: id.Key}
			if prior, found := keys[key]; found && prior != id {
				s.conflict = true
				s.keyConflict = s.keyConflict || id.Actor == r.Request.Actor && id.Key == r.Request.Key
			}
			keys[key] = id
		}
	}
	noteRequest := func(id RequestID) {
		bindRequest(id)
		if id.valid() && id.Scope == scope {
			knownRequests[id] = struct{}{}
		}
	}
	var records []*RequestRecord
	var uncertainRequests []RequestID
	requests := make(map[requestSlot]RequestRecord)
	seenRequests := make(map[RequestRecord]struct{})
	competingRows := make(map[requestSlot]bool)
	sendFacts := make(sendFacts)
	deliveries := deliveryHistory{sends: make(deliveryBindings), landings: make(deliveryBindings)}
	unboundArchives := make(map[RequestRecord]struct{})
	archivedBeforeSend := make(map[RequestID]LandingID)
	for i := range f.Requests {
		record := &f.Requests[i]
		unboundDelivery := record.unboundDelivery()
		if record.State == Archived && record.SettledAttempt != (AttemptID{}) && !unboundDelivery {
			sendFacts.add(record.SettledAttempt, record.Proof, archiveBinding, 0)
		}
		relation, conflict := requestScope(scope, *record)
		if relation != excluded && unboundDelivery {
			unboundArchives[*record] = struct{}{}
			uncertainRequests = append(uncertainRequests, record.ID)
		}
		if !s.recordScope(relation, conflict, record.Writer) {
			if relation == possible {
				uncertainRequests = append(uncertainRequests, record.ID)
			}
			continue
		}
		slot := slotOf(record.ID)
		if _, duplicate := seenRequests[*record]; duplicate {
			continue
		}
		if previous, duplicate := requests[slot]; duplicate && previous != *record {
			competingRows[slot], s.conflict = true, true
		}
		requests[slot], seenRequests[*record] = *record, struct{}{}
		noteRequest(record.ID)
		if !s.validRequestRecord(*record) {
			uncertainRequests = append(uncertainRequests, record.ID)
			continue
		}
		records = append(records, record)
		if record.State == Archived && record.SettledAttempt != (AttemptID{}) && record.Writer == WriterExcluded {
			sendFacts.add(record.SettledAttempt, record.Proof, archiveBinding, parseTerminal(record.Result))
		}
		if record.State == Archived && record.Cursor.Next == Done &&
			record.Writer == WriterExcluded && record.Result == (Result{Send: NotSent}) {
			archivedBeforeSend[record.ID] = record.Origin
		}
	}
	landings := make(landingHistory)
	for i := range f.Landings {
		l := &f.Landings[i]
		relation, conflict := scopeRelation(scope, l.ID.Scope, l.Origin.Scope)
		phase, issue := checkLanding(*l)
		row := observedLanding{*l, phase, issue}
		if relation != excluded {
			if !landings.add(row) {
				continue
			}
			s.conflict = s.conflict || len(landings[l.ID]) > 1
			d := Delivery{LandingID: l.ID}
			if l.Proof == Verified {
				d.Head, d.Remote = l.Head, l.Remote
			}
			deliveries.landings.add(d, !l.validRecord())
		}
		if !s.recordScope(relation, conflict, l.Writer) {
			if f.CheckoutID != "" && l.Checkout.ID == f.CheckoutID &&
				(l.Proof != Verified || l.Writer != WriterExcluded || !l.Checkout.complete()) {
				s.protection.CheckoutBusy = true
			}
			continue
		}
		_, beforeCAS := phase.(preparedLanding)
		noteRequest(l.Origin)
		if beforeCAS && archivedBeforeSend[l.Origin] == l.ID {
			continue
		}
		s.sampleLanding(f, r, row)
	}

	scopedAttempts := s.collectAttempts(f, scope, sendFacts, noteRequest)
	knownRequests[r.Request] = struct{}{}
	for id := range sendFacts {
		if id.valid() && id.Request.Scope == scope && id.Delivery.Scope == scope {
			knownRequests[id.Request] = struct{}{}
		}
	}
	attempts := s.mergeSends(f, r, sendFacts, knownRequests, landings, deliveries.sends, bindRequest)
	for _, weak := range uncertainRequests {
		for id := range knownRequests {
			if requestRelation(weak, id) != excluded {
				attempts.forRequest(id).ambiguous = true
			}
		}
	}
	for _, raw := range scopedAttempts {
		history := attempts.forRequest(raw.ID.Request)
		s.sampleAttempt(f, r, raw, history)
	}

	s.finishSends(f, r, attempts, landings, deliveries.sends)
	for record := range unboundArchives {
		deliveries.sends.addUnboundArchive(record, attempts.forRequest(record.ID))
	}
	if f.Plan.Landing.valid() {
		preflight := f.Plan.Preflight.Delivery
		claims := deliveries.sends.forLanding(Delivery{LandingID: f.Plan.Landing, Head: preflight.Head, Remote: preflight.Remote})
		s.deliveryDrift = claims.conflict
		if claims.incomplete && r.Intent == Publish {
			s.unknown, s.protection.TaskBusy = true, true
		}
	}
	if s.pending != nil {
		l := s.pending.location
		s.checkSharedDelivery(deliveries, Delivery{LandingID: l.Landing.ID, Head: l.Head})
	}

	for _, record := range records {
		history := attempts.forRequest(record.ID)
		if record.State == Archived && record.Result.Local == LocalLanded {
			landing := record.Origin
			if record.SettledAttempt != (AttemptID{}) {
				landing = record.SettledAttempt.Delivery.LandingID
			}
			if landing != (LandingID{}) {
				s.witnessLanding(f.Plan, landing, landings)
			}
		}
		s.sampleRequest(f, r, record, history, landings, deliveries, !competingRows[slotOf(record.ID)])
		if history.shared.cursor.Next != 0 {
			bound := s.bindSharedRow(*record, history.shared, deliveries, history)
			if bound && history.outstanding == 1 && !history.sharedUncertain() && !history.laterThan(history.latest.id) {
				s.offer(f, r, history.shared)
			}
		}
	}
	if r.Request.Key != "" && s.keyed == nil {
		id, found := keys[requestKey{actor: r.Request.Actor, key: r.Request.Key}]
		s.keyConflict = s.keyConflict || found && id != r.Request
	}
	s.sends = attempts.forRequest(r.Request)
	s.protection.TaskBusy = s.protection.TaskBusy || s.conflict || s.rowConflict
	return s
}

func (s *snapshot) witnessLanding(p Plan, id LandingID, landings landingHistory) {
	s.guardRelatedLanding(p, id, landings)
	s.conflict = s.conflict || landings.beforeCAS(id)
	if id == p.Landing && p.MissingLanding.disputesRecord() {
		s.planConflict, s.protection.TaskBusy = true, true
	}
}

func (s *snapshot) guardRelatedLanding(p Plan, id LandingID, landings landingHistory) {
	if landingRelation(id, p.Landing) == possible {
		s.guardLandingAbsence(p, id, landings)
	}
}

func (s *snapshot) checkSharedDelivery(history deliveryHistory, d Delivery) bool {
	claims := history.landings.forLanding(d).merge(history.sends.forLanding(d))
	s.rowConflict = s.rowConflict || claims.conflict
	if claims.incomplete || claims.unresolved {
		s.unknown, s.protection.TaskBusy = true, true
	}
	return !claims.conflict && !claims.incomplete && !claims.unresolved
}

func (s *snapshot) sharedDeliveryMatches(d Delivery, history deliveryHistory, sends *sendProgress) bool {
	matched := s.checkSharedDelivery(history, d)
	for id := range sends.evidence {
		if landingRelation(id.Delivery.LandingID, d.LandingID) == excluded {
			s.rowConflict = true
			return false
		}
	}
	return matched
}

func (s *snapshot) bindSharedRow(record RequestRecord, item settlement, deliveries deliveryHistory, sends *sendProgress) bool {
	if record.ID != item.request || record.Cursor != item.cursor {
		s.conflict = true
		return false
	}
	if record.Origin != (LandingID{}) && record.Origin != item.attempt.Delivery.LandingID {
		s.rowConflict = true
		return false
	}
	if !s.sharedDeliveryMatches(item.attempt.Delivery, deliveries, sends) {
		return false
	}
	if item.cursor.Next == HostRequest {
		return record.State == Admitted || record.State == Reservation
	}
	if record.State != Archived || record.SettledAttempt == (AttemptID{}) {
		return false
	}
	if record.SettledAttempt != item.attempt || parseTerminal(record.Result) != item.outcome {
		s.conflict = true
		return false
	}
	return true
}

type requestSlot struct {
	actor ports.PrincipalID
	id    string
}

func slotOf(id RequestID) requestSlot {
	return requestSlot{actor: id.Actor, id: id.ID}
}

type requestKey struct {
	actor ports.PrincipalID
	key   ports.RequestKey
}

type attemptSlot struct {
	requestSlot
	seq uint64
}

func requestScope(scope Scope, record RequestRecord) (relationship, bool) {
	scopes := []Scope{record.ID.Scope}
	if record.Origin != (LandingID{}) {
		scopes = append(scopes, record.Origin.Scope)
	}
	if record.SettledAttempt != (AttemptID{}) {
		scopes = append(scopes, record.SettledAttempt.Request.Scope, record.SettledAttempt.Delivery.Scope)
	}
	return scopeRelation(scope, scopes...)
}

func (s *snapshot) recordScope(relation relationship, conflict bool, writer Writer) bool {
	if relation == possible {
		s.writer(writer)
		s.unknown, s.protection.TaskBusy = true, true
		s.conflict = s.conflict || conflict
	}
	return relation == related
}

func (s *snapshot) validRequestRecord(record RequestRecord) bool {
	s.writer(record.Writer)
	if s.issue(record.Proof, record.ID.valid() &&
		record.State >= Admitted && record.State <= Archived && record.Phase <= InProgress) {
		return false
	}
	attempt := record.SettledAttempt
	if record.State != Archived && (record.Result != (Result{}) || attempt != (AttemptID{})) {
		s.conflict = true
		return false
	}
	if s.issue(record.Proof, record.Cursor.valid() && (record.Origin == (LandingID{}) || record.Origin.valid())) {
		return false
	}
	if record.State != Archived {
		return !s.issue(record.Proof, record.Cursor.Next == HostRequest)
	}
	if s.issue(record.Proof, record.Cursor.Next > HostRequest && parseTerminal(record.Result) != 0) {
		return false
	}
	if attempt != (AttemptID{}) && !attempt.valid() && record.unboundDelivery() {
		s.rowConflict = s.rowConflict || requestRelation(attempt.Request, record.ID) == excluded ||
			record.Origin != (LandingID{}) && landingRelation(attempt.Delivery.LandingID, record.Origin) == excluded
		return false
	}
	if s.issue(record.Proof, attempt == (AttemptID{}) || attempt.valid()) {
		return false
	}
	if attempt != (AttemptID{}) && (attempt.Request != record.ID || record.Result.Local != LocalLanded ||
		record.Origin != (LandingID{}) && record.Origin != attempt.Delivery.LandingID) {
		s.rowConflict = true
		return false
	}
	return true
}

func (s *snapshot) issue(proof Quality, valid bool) bool {
	s.conflict = s.conflict || proof == Contradictory
	if proof != Verified || !valid {
		s.unknown = true
		s.protection.TaskBusy = true
		s.oldWriter = s.oldWriter || proof != Verified
		return true
	}
	return false
}

func (s *snapshot) writer(w Writer) {
	if w != WriterExcluded {
		s.oldWriter = true
		s.protection.TaskBusy = true
	}
}

func (s *snapshot) sampleLanding(f Facts, r Request, row observedLanding) {
	l, phase := row.fact, row.phase
	s.writer(l.Writer)
	if row.issue == EvidenceConflict {
		s.conflict = true
		s.protection.TaskBusy = true
	}
	if s.issue(l.Proof, l.validRecord()) {
		return
	}
	if l.Checkout.State == CheckoutPending {
		if s.pending != nil {
			s.conflict = true
		}
		s.pending = &pendingCheckout{location: checkoutLocation(l), witnessed: phase != nil}
		s.protection.TaskBusy = true
	}
	planned := f.Plan.Landing
	s.otherLanding = s.otherLanding || l.Origin == r.Request && l.ID != planned
	if l.ID == planned {
		s.landing, s.landingSeen = phase, true
		s.planConflict = s.planConflict || f.Plan.MissingLanding.disputesRecord()
	} else if l.ID.Product == planned.Product && planned.valid() {
		if l.ID.Ref == planned.Ref || l.ID.Artifact != planned.Artifact || l.ID.Candidate != planned.Candidate {
			// Same product ID alone cannot establish this plan's original C,
			// input, acceptance run, or target witness.
			s.planConflict = true
		} else if l.State == Updated && l.witnessed() && l.Checkout.complete() {
			s.planConflict = s.planConflict || s.priorTarget
			s.priorTarget = true
			s.fallback = l.Fallback && l.ID.Ref != mainRef || s.fallback
		} else {
			s.otherWork = true
		}
	}
	if l.State == Prepared || !l.Checkout.complete() {
		s.protection.TaskBusy = true
		s.otherWork = s.otherWork || r.Intent != Publish || l.ID != planned || l.Origin != r.Request
	}
	if l.State == Updated && !l.witnessed() && (l.ID.Product == planned.Product || !l.Checkout.complete()) {
		s.unknown = true
	}
	if l.State == Updated && l.Checkout.State != CheckoutPending && !l.Checkout.complete() {
		s.unknown = true
	}
}

func (s *snapshot) offer(f Facts, r Request, item settlement) {
	// Visibility of a request is distinct from authority to settle its row.
	if (item.request.Actor == r.Request.Actor || f.Access.Settle) && item.less(s.settlement) {
		s.settlement = item
	}
}

func (s *snapshot) sampleAttempt(f Facts, r Request, raw Attempt, sends *sendProgress) {
	s.writer(raw.Writer)
	sends.outstanding++
	report, bound := sends.evidence[raw.ID]
	if s.issue(raw.Proof, bound && validProtocol(raw.Protocol) && raw.Cursor.valid() &&
		raw.State >= Unclaimed && raw.State <= Closed && (raw.State == Closed || raw.Cursor.Next == HostAttempt)) {
		return
	}
	receipt := report.receipts.exact()
	a, outcome, reason := checkAttempt(raw, receipt,
		sends.ambiguous || len(sends.possible) != 0 || report.sources&retainedReceipt != 0 && receipt == 0)
	s.conflict = s.conflict || reason == EvidenceConflict
	if reason != "" {
		s.unknown, s.protection.TaskBusy = true, true
		s.otherWork = true
		if raw.ID.Request.Actor == r.Request.Actor {
			unresolved := checkedAttempt{id: raw.ID, protocol: raw.Protocol, cursor: raw.Cursor}
			s.keepUnresolved(&unresolved)
		}
		return
	}
	if a.id == f.Plan.NextAttempt {
		s.attempt = &a
		s.planConflict = s.planConflict || f.Plan.MissingAttempt.disputesRecord()
	}
	if a.id == f.Plan.Repair.Rejection {
		s.repairAttempt = &a
	}
	closed, isClosed := a.phase.(closedAttempt)
	unclaimed := a.unclaimed() && a.protocol == Fenced
	archived := report.archives.exact()
	if isClosed && a.writer == WriterExcluded {
		report.closed = closed.outcome
		sends.evidence[raw.ID] = report
	}
	if archived != 0 && (a.unclaimed() && archived != landedUnsent ||
		isClosed && archived.disputes(closed.outcome)) {
		s.rowConflict = true
	}
	var item settlement
	if isClosed && a.cursor.Next == Done && a.writer == WriterExcluded {
		sends.outstanding--
	} else {
		s.protection.TaskBusy = true
		if a.writer == WriterExcluded {
			if outcome == 0 && unclaimed && r.Intent == Recover && r.Request == a.id.Request &&
				!sends.ambiguous && len(sends.possible) == 0 && !sends.laterThan(a.id) && !sends.retainedAtOrAfter(a.id.Sequence) && f.Current.Exclusive &&
				(a.id != f.Plan.NextAttempt || !f.Plan.MissingAttempt.disputesRecord()) {
				outcome = landedUnsent
			}
			if outcome != 0 && a.cursor.Next < Done {
				item = settlement{request: a.id.Request, attempt: a.id, cursor: a.cursor, outcome: outcome}
			}
		}
		if !unclaimed || a.writer != WriterExcluded || r.Intent != Publish || r.Mode != Push ||
			(!r.Continue && r.Request.Key != "") || a.id != f.Plan.NextAttempt || a.id.Request != r.Request {
			s.otherWork = true
			if a.id.Request.Actor == r.Request.Actor {
				s.keepUnresolved(&a)
			}
		}
	}
	if sends.latest == nil || a.id.Sequence > sends.latest.id.Sequence {
		sends.latest, sends.shared = &a, settlement{}
		if item.cursor.Next > HostAttempt {
			sends.shared = item
		}
	}
	switch {
	case item.cursor.Next == HostAttempt:
		s.offer(f, r, item)
	case item.cursor.Next > HostAttempt:
		stage := uint8(1) << item.cursor.Next
		s.conflict = s.conflict || sends.sharedStages&stage != 0
		sends.sharedStages |= stage
	}
}

func (s *snapshot) keepUnresolved(a *checkedAttempt) {
	if s.unresolved == nil || a.order().less(s.unresolved.order()) {
		s.unresolved = a
	}
}

func (s *snapshot) sampleRequest(f Facts, r Request, record *RequestRecord, sends *sendProgress,
	landings landingHistory, deliveries deliveryHistory, canReplay bool) {
	id := record.ID
	hasSend := sends.hasSend() || record.SettledAttempt != (AttemptID{})
	origin := landings.originOf(id)
	hasStarted := origin == related || hasSend || record.Origin != (LandingID{}) || record.Phase == InProgress
	if record.MissingStart.Record == Contradictory ||
		hasStarted && (record.Phase == Pristine || record.MissingStart.proves()) ||
		hasSend && record.MissingSend.proves() {
		s.conflict = true
	}
	if r.Intent == Publish && id == r.Request && record.State == Admitted {
		if s.otherLanding || sends.differentOrigin || record.Origin != (LandingID{}) && record.Origin != f.Plan.Landing {
			s.planConflict, s.protection.TaskBusy = true, true
		}
	}
	if s.pending != nil && id == s.pending.location.Landing.Origin {
		s.pending.requestRow = record.Cursor.Version
		if record.Origin != (LandingID{}) && record.Origin != s.pending.location.Landing.ID {
			s.conflict = true
		}
	}
	if sameRequestSlot(id, r.Request) && id != r.Request {
		s.keyConflict = true
	}
	modeConflict := r.Intent == Publish && record.Mode.valid() && record.Mode != r.Mode
	s.keyConflict = s.keyConflict || id == r.Request && modeConflict
	if id.Actor == r.Request.Actor && id.Key != "" && id.Key == r.Request.Key {
		if id.Digest != r.Request.Digest || modeConflict || s.keyed != nil {
			s.keyConflict = true
		}
		if canReplay {
			s.keyed = record
		}
	}
	if record.State == Archived && record.Cursor.Next == Done {
		return
	}
	pristine := record.State == Admitted && record.Phase == Pristine
	continuing := record.State == Admitted && record.Phase == InProgress &&
		r.Intent == Publish && id == r.Request && r.Continue
	if id == r.Request && (pristine || continuing) {
		s.admitted = record
	}
	if pristine && record.Writer == WriterExcluded && (r.Intent != Recover || !record.MissingStart.proves()) {
		return
	}
	s.protection.TaskBusy = s.protection.TaskBusy || record.State != Admitted || record.Phase != InProgress ||
		sends.latest == nil || sends.outstanding != 0 || record.Writer != WriterExcluded
	s.otherWork = s.otherWork || !continuing
	if id.Actor == r.Request.Actor && (s.original == nil || id == r.Request ||
		s.original.ID != r.Request && id.ID < s.original.ID.ID) {
		s.original = record
	}
	if record.Writer != WriterExcluded {
		return
	}
	switch record.State {
	case Archived:
		attempt := record.SettledAttempt
		if attempt != (AttemptID{}) {
			if !s.sharedDeliveryMatches(attempt.Delivery, deliveries, sends) {
				return
			}
		}
		if sends.sharedUncertain() {
			return
		}
		if sends.latest != nil {
			if sends.outstanding != 0 || record.SettledAttempt != sends.latest.id ||
				sends.laterThan(sends.latest.id) {
				return
			}
			if closed, ok := sends.latest.phase.(closedAttempt); !ok || parseTerminal(record.Result) != closed.outcome {
				s.conflict = true
				return
			}
		} else if hasSend {
			return
		}
		if attempt != (AttemptID{}) {
			s.offer(f, r, settlement{request: id, attempt: attempt, cursor: record.Cursor, outcome: parseTerminal(record.Result)})
			return
		}
		if item, ok := localSettlement(*record, landings); ok && s.checkLocalDelivery(deliveries, item) {
			s.offer(f, r, item)
		}
	case Admitted:
		if !hasStarted && origin == excluded && !sends.sharedUncertain() && record.MissingStart.proves() &&
			r.Intent == Recover && id == r.Request && f.Current.Exclusive {
			s.offer(f, r, settlement{request: id, cursor: record.Cursor, outcome: unsent})
		}
	case Reservation:
		if !hasSend && !sends.sharedUncertain() && record.MissingSend.proves() && f.Current.Exclusive {
			if item, ok := localSettlement(*record, landings); ok && s.checkLocalDelivery(deliveries, item) {
				s.offer(f, r, item)
			}
		}
	}
}

func (s *snapshot) checkLocalDelivery(deliveries deliveryHistory, item settlement) bool {
	return item.landing.id == (LandingID{}) ||
		s.checkSharedDelivery(deliveries, Delivery{LandingID: item.landing.id, Head: item.head})
}

// A local archive advances on the same original evidence used to account for
// the reservation. Its stored outcome must still agree with that evidence.
func localSettlement(record RequestRecord, landings landingHistory) (settlement, bool) {
	item := settlement{request: record.ID, cursor: record.Cursor, outcome: unsent}
	for _, rows := range landings {
		for _, row := range rows {
			l := row.fact
			if requestRelation(l.Origin, record.ID) == excluded &&
				(record.Origin == (LandingID{}) || landingRelation(l.ID, record.Origin) == excluded) {
				continue
			}
			if item.landing.id != (LandingID{}) || l.ID != record.Origin || l.Origin != record.ID ||
				l.Writer != WriterExcluded {
				return settlement{}, false
			}
			switch l := row.phase.(type) {
			case preparedLanding:
				item.landing = l.landingBinding
			case updatedLanding:
				if !l.checkout.complete() {
					return settlement{}, false
				}
				item.landing, item.head, item.outcome = l.landingBinding, l.head, landedUnsent
			case equivalentLanding:
				if !l.checkout.complete() {
					return settlement{}, false
				}
				item.landing, item.head, item.outcome = l.landingBinding, l.head, landedUnsent
				if record.State == Archived && record.Result.Local == LocalEmpty {
					item.outcome = emptyUnsent
				}
			default:
				return settlement{}, false
			}
		}
	}
	if record.State == Archived {
		if item.landing.id == (LandingID{}) && record.Origin == (LandingID{}) &&
			parseTerminal(record.Result) == emptyUnsent {
			item.outcome = emptyUnsent
		}
		if item.outcome != parseTerminal(record.Result) {
			return settlement{}, false
		}
	}
	return item, record.Origin == item.landing.id
}
