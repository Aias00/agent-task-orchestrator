package publication

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestT08StopAndInputProtection(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Claimed)
	a.Writer = WriterMayAct
	stop := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
	stop.ID.ID, stop.ID.Key, stop.ID.Digest = "stop-1", "stop-1", sha("d")

	d := expect(t, f, r, Wait, OutstandingWriter)
	if !d.Protection.TaskBusy || d.Attempt != a.ID {
		t.Fatal("in-flight sender failed to protect same-task STOP, input, cleanup and publication")
	}
	if got := DecideStop(f, f.Current.Versions, stop, StopRecord{}); got.Action != StopRetrySameKey {
		t.Fatalf("unadmitted STOP = %s", got.Action)
	}
	row := StopRecord{StopRequest: stop, Proof: Verified, Row: Cursor{Next: ControlCommand, Version: 24, Owner: f.Current.Holder}}
	if got := DecideStop(f, f.Current.Versions, stop, row); got.Action != StopRecordBusy ||
		got.Original != stop || got.Row != 24 || got.Versions != f.Current.Versions {
		t.Fatalf("registered STOP lost its fixed busy settlement: %+v", got)
	}
	unauthorized := f
	unauthorized.Access.Settle = false
	if DecideStop(unauthorized, f.Current.Versions, stop, row).Action != StopDenied {
		t.Fatal("STOP busy settlement worked with authority removed")
	}

	a.Writer, a.State, a.Cursor.Next = WriterExcluded, Closed, Done
	a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: OtherRejection}
	d = expect(t, f, r, Wait, ReconcileOriginal)
	if d.Protection.TaskBusy {
		t.Fatal("definitive old result retained the send's restrictions")
	}
	row.Busy = true
	if DecideStop(f, f.Current.Versions, stop, row).Action != StopReplayBusy {
		t.Fatal("registered busy STOP replay changed with publication state")
	}
	changed := stop
	changed.ExpectedRun = run("3")
	if DecideStop(f, f.Current.Versions, changed, row).Reason != RequestConflict {
		t.Fatal("old STOP key was reused for a different run")
	}
	if DecideStop(f, f.Current.Versions, stop, StopRecord{}).Action != StopUseTaskRules {
		t.Fatal("new STOP did not return to normal task rules")
	}

	other, request := fixture()
	other.Access.Task, request.Request.Task = taskID("2"), taskID("2")
	other.Plan.Landing.Task, other.Requests[0].ID.Task = taskID("2"), taskID("2")
	other.Plan.TaskRef.Ref = "refs/heads/ato/" + string(other.Access.Task)
	other.Plan.Acceptance.Artifact, other.Plan.TaskRef.Artifact = other.Plan.Landing.Artifact, other.Plan.Landing.Artifact
	a.Writer, a.State, a.Cursor.Next = WriterMayAct, Claimed, HostAttempt
	other.Attempts = f.Attempts
	if d := expect(t, other, request, PrepareLanding, NewLanding); d.Protection.TaskBusy {
		t.Fatal("unrelated task inherited sender restrictions")
	}
	recovery, _ := recoveryFixture()
	other.Landings = recovery.Landings
	if d := expect(t, other, request, Wait, SharedCheckout); d.Protection.TaskBusy || !d.Protection.CheckoutBusy {
		t.Fatal("shared checkout protection leaked into unrelated task controls")
	}
}

func TestT09T11T12DeliveryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Facts, *Request, *Attempt)
		action Action
		reason Reason
		send   SendResult
	}{
		{"T09 exact receipt offline and missing local witness", func(f *Facts, _ *Request, a *Attempt) {
			f.Plan.Preflight.Proof, f.Landings[0].Witness = Unreadable, Missing
			a.Receipts = []Receipt{rejected(a.ID, NonFastForward)}
		}, Settle, OriginalOutcome, Rejected},
		{"T09 same run earlier receipt", func(_ *Facts, _ *Request, a *Attempt) {
			old := a.ID
			old.Sequence--
			a.Receipts = []Receipt{rejected(old, NonFastForward)}
		}, Wait, EvidenceUnknown, SendUnknown},
		{"T09 receipt missing remote or attempt", func(_ *Facts, _ *Request, a *Attempt) {
			old := a.ID
			old.Delivery.Remote, old.Sequence = "", 0
			a.Receipts = []Receipt{rejected(old, NonFastForward)}
		}, Wait, EvidenceUnknown, SendUnknown},
		{"T09 complete slot with wrong ref", func(_ *Facts, _ *Request, a *Attempt) {
			bad := a.ID
			bad.Delivery.Ref = "refs/heads/other"
			a.Receipts = []Receipt{rejected(bad, NonFastForward)}
		}, Deny, EvidenceConflict, SendUnknown},
		{"T11 remote already contains L and writer fenced", func(_ *Facts, _ *Request, a *Attempt) {
			a.Observation = contains(a.ID.Delivery)
		}, Settle, OriginalOutcome, TargetSatisfied},
		{"T11 remote contains L with surviving writer", func(_ *Facts, _ *Request, a *Attempt) {
			a.Observation, a.Writer = contains(a.ID.Delivery), WriterMayAct
		}, Wait, OutstandingWriter, SendUnknown},
		{"T11 unstable or shallow history", func(_ *Facts, _ *Request, a *Attempt) {
			a.Observation = contains(a.ID.Delivery)
			a.Observation.StableHistory = false
		}, Wait, EvidenceUnknown, SendUnknown},
		{"T11 negative observation alone", func(_ *Facts, _ *Request, a *Attempt) {
			a.Observation = contains(a.ID.Delivery)
			a.Observation.State = RemoteDoesNotContain
		}, Wait, EvidenceUnknown, SendUnknown},
		{"T11 confirmed never launched", func(_ *Facts, _ *Request, a *Attempt) {
			a.Receipts = []Receipt{{ID: a.ID, Proof: Verified, Protocol: Fenced, Send: NotSent}}
		}, Settle, OriginalOutcome, NotSent},
		{"T12 legacy input gap admits bound original settlement", func(f *Facts, _ *Request, a *Attempt) {
			a.ID.Delivery.Input = Input{}
			f.Landings[0].ID.Input = Input{}
			a.Receipts = []Receipt{rejected(a.ID, OtherRejection)}
		}, Settle, OriginalOutcome, Rejected},
		{"T12 legacy broad failed stays unknown", func(_ *Facts, _ *Request, a *Attempt) {
			legacy := rejected(a.ID, OtherRejection)
			legacy.Protocol = Legacy
			a.Receipts = []Receipt{legacy}
		}, Wait, EvidenceUnknown, SendUnknown},
		{"T12 local timeout stays unknown", func(_ *Facts, _ *Request, a *Attempt) {
			a.Receipts = []Receipt{{ID: a.ID, Proof: Unreadable}}
		}, Wait, EvidenceUnknown, SendUnknown},
		{"T12 readable archive independent of input", func(f *Facts, r *Request, _ *Attempt) {
			r.Intent, r.Continue = Observe, false
			f.Requests[0].State, f.Requests[0].Cursor.Next = Archived, Done
			f.Requests[0].Mode = 0
			f.Requests[0].Result = Result{Local: LocalLanded, Send: NotSent}
			f.Current.Input = Input{}
		}, Replay, ArchivedResult, NotSent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			a := attempt(&f, Claimed)
			a.ID.Sequence = 2
			tc.change(&f, &r, a)
			d := expect(t, f, r, tc.action, tc.reason)
			if d.Result.Send != tc.send || !d.Protection.TaskBusy {
				t.Fatal("incorrect terminal classification or protection released")
			}
			if d.Action == Settle && (d.Attempt != a.ID || d.Stage != HostAttempt || d.Row != a.Cursor.Version) {
				t.Fatal("settlement selected another attempt or stale row")
			}
		})
	}
}

func contains(d Delivery) RemoteObservation {
	return RemoteObservation{Delivery: d, Proof: Verified, State: RemoteContains, StableHistory: true}
}

func TestT13RequestsAndPreflight(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	old := f.Requests[0]
	old.State, old.Cursor.Next = Archived, Done
	old.Result = Result{Local: LocalLanded, Send: Sent}
	f.Requests[0] = old
	a := attempt(&f, Closed)
	a.Cursor.Next, a.Result = Done, old.Result
	f.Plan.Preflight.Proof = Unreadable
	expect(t, f, r, Replay, ArchivedResult)
	r.Continue, r.Request.ID = false, "new-invocation"
	expect(t, f, r, Replay, ArchivedResult)
	r.Request.Digest = sha("e")
	expect(t, f, r, Deny, RequestConflict)

	// A new explicit key and an admitted keyless invocation each preflight.
	for _, key := range []ports.RequestKey{"fresh-key", ""} {
		t.Run("key="+string(key), func(t *testing.T) {
			next, q := fixture()
			next.Landings, next.Plan.MissingLanding = f.Landings, Absence{}
			next.Plan.Target, next.Plan.TargetHead, next.Plan.TargetWitness = f.Plan.Target, f.Plan.TargetHead, f.Plan.TargetWitness
			next.Attempts = f.Attempts
			q.Request = r.Request
			q.Request.ID, q.Request.Key, q.Continue = "new-request", key, true
			next.Requests[0].ID = q.Request
			next.Requests = append(next.Requests, old)
			next.Plan.NextAttempt.Request = q.Request
			expect(t, next, q, RegisterSend, NewAttempt)
			next.Plan.Preflight.State = PreflightSatisfied
			expect(t, next, q, Skip, RemoteAlreadyMet)
			for _, state := range []PreflightState{PreflightUnknown, PreflightDenied} {
				next.Plan.Preflight.State = state
				d := expect(t, next, q, Deny, RemoteUnverified)
				if d.Protection.TaskBusy {
					t.Fatal("preflight failure became a possibly sent attempt")
				}
			}
			next.Plan.Preflight.State = PreflightPassed
			next.Plan.Preflight.Delivery.Remote = sha("e")
			next.Plan.NextAttempt.Delivery = next.Plan.Preflight.Delivery
			expect(t, next, q, Deny, RemoteUnverified)
		})
	}

	f.Requests[0].State, f.Requests[0].Cursor.Next = Admitted, HostRequest
	f.Requests[0].Result = Result{}
	f.Attempts = nil
	r.Request = f.Requests[0].ID
	expect(t, f, r, Wait, ReconcileOriginal)
}

func TestT14ScopeAndBranchCreation(t *testing.T) {
	f, r := fixture()
	f.Plan.CreateTarget, f.Plan.CreateAuthorized, f.Plan.TargetHead = true, true, ""
	d := expect(t, f, r, PrepareLanding, NewLanding)
	if !d.CreateTarget || d.Previous != f.Plan.Previous {
		t.Fatal("new branch lost its authorized baseline")
	}
	f.Plan.CreateAuthorized = false
	expect(t, f, r, Deny, TargetUnverified)

	f, r = fixture()
	landed(&f, r)
	// Previous can carry the existing history permitted by mainline's
	// preflight. The independent T14 pre-L scope extension is not applied.
	f.Plan.Target, f.Plan.TargetHead = TargetContainsLanding, oid("9")
	f.Landings[0].Shape = RepairMerge
	d = expect(t, f, r, RegisterSend, NewAttempt)
	if d.Head != f.Landings[0].Head || d.Attempt.Delivery.Head != d.Head {
		t.Fatal("valid double-parent witness was replaced by current branch head")
	}
	f.Landings[0].Shape = LandingShape(99)
	expect(t, f, r, Wait, EvidenceUnknown)
}

func TestT15RepairBudgetAndReasons(t *testing.T) {
	for _, tc := range []struct {
		max, round int
		replay     bool
		action     Action
		reason     Reason
	}{
		{0, 0, false, Reaccept, TargetMoved}, {0, 1, false, Deny, RepairBudget},
		{1, 0, false, Reaccept, TargetMoved}, {1, 1, false, Deny, RepairBudget},
		{3, 2, false, Reaccept, TargetMoved}, {3, 3, false, Deny, RepairBudget},
		{4, 3, false, Deny, RepairBudget}, {3, 3, true, Watch, RepairRecorded},
	} {
		f, r := fixture()
		prepared(&f, r)
		f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
		f.Plan.Repair.MaxAttempts, f.Plan.Repair.Round, f.Plan.Repair.Replayed = tc.max, tc.round, tc.replay
		d := expect(t, f, r, tc.action, tc.reason)
		if d.Action == Reaccept && (d.NextRound != tc.round+1 || d.RepairPlan != f.Plan.Repair.Plan ||
			d.Attempt != (AttemptID{}) || d.Head != "") {
			t.Fatal("repair round attempted to resend an old landed OID")
		}
		if d.Action != Reaccept && d.NextRound != 0 {
			t.Fatal("budget consumed without a new plan")
		}
	}
	for _, kind := range []Rejection{NonFastForward, FetchFirst, OtherRejection} {
		f, r := fixture()
		landed(&f, r)
		a := attempt(&f, Claimed)
		a.Receipts = []Receipt{rejected(a.ID, kind)}
		f.Plan.Repair.Rejection = a.ID
		f.Plan.Preflight.State, f.Plan.Preflight.Head = PreflightRepairableAdvance, oid("9")
		expect(t, f, r, Settle, OriginalOutcome)
		a.State, a.Cursor.Next = Closed, Done
		a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: kind}
		if kind == OtherRejection {
			expect(t, f, r, Deny, RepairAdmission)
			continue
		}
		expect(t, f, r, Reaccept, ExactRejection)
		f.Plan.Repair.Automatic = false
		expect(t, f, r, Deny, RepairAdmission)
	}
}

func TestT15RejectionBindsExecutionRun(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Closed)
	a.Cursor.Next = Done
	a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
	a.Receipts = []Receipt{rejected(a.ID, NonFastForward)}
	f.Plan.Repair.Rejection = a.ID
	f.Plan.Preflight.State, f.Plan.Preflight.Head = PreflightRepairableAdvance, oid("9")
	expect(t, f, r, Reaccept, ExactRejection)
	f.Plan.Repair.Replayed = true
	if d := expect(t, f, r, Watch, RepairRecorded); d.NextRound != 0 || d.RepairPlan != f.Plan.Repair.Plan {
		t.Fatal("replayed plan consumed repair budget or lost its identity")
	}
	a.ID.Run = run("3")
	a.Receipts = []Receipt{rejected(a.ID, NonFastForward)}
	f.Plan.Repair.Rejection = a.ID
	for _, replayed := range []bool{false, true} {
		f.Plan.Repair.Replayed = replayed
		expect(t, f, r, Deny, RepairAdmission)
	}
}

func TestT16PreparedLandingCannotAlreadyHaveSend(t *testing.T) {
	for _, state := range []AttemptState{Unclaimed, Claimed, Closed} {
		f, r := fixture()
		prepared(&f, r)
		expect(t, f, r, UpdateTarget, PreparedLanding)
		a := attempt(&f, state)
		if state == Closed {
			a.Cursor.Next = Done
			a.Result = Result{Local: LocalLanded, Send: Sent}
		}
		expect(t, f, r, Deny, EvidenceConflict)
		f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
		expect(t, f, r, Deny, EvidenceConflict)
		// An attempt may point at the same landing through another request.
		a.ID.Request.ID, a.ID.Request.Key = "different-invocation", ""
		expect(t, f, r, Deny, EvidenceConflict)
		f.Attempts = nil
		expect(t, f, r, Reaccept, TargetMoved)
	}
}

func TestT17ConflictingAttemptsCannotSettleSharedRow(t *testing.T) {
	for _, stage := range []Stage{HostRequest, NodeLog, ControlCommand} {
		f, r := fixture()
		landed(&f, r)
		old := attempt(&f, Closed)
		old.Cursor.Next = stage
		old.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
		record := &f.Requests[0]
		record.Cursor = old.Cursor
		if stage != HostRequest {
			record.State, record.Result, record.SettledAttempt = Archived, old.Result, old.ID
		}
		r.Intent = Recover
		expect(t, f, r, Settle, OriginalOutcome)
		next := *old
		next.ID.Sequence++
		next.Result = Result{Local: LocalLanded, Send: Sent}
		f.Attempts = append(f.Attempts, next)
		d := expect(t, f, r, Deny, EvidenceConflict)
		slices.Reverse(f.Attempts)
		if reverse := expect(t, f, r, Deny, EvidenceConflict); reverse != d || !d.Protection.TaskBusy {
			t.Fatal("shared row conflict depends on slice order or released protection")
		}
		f.Attempts[1].Cursor.Next = Done
		if stage != HostRequest {
			record.Result, record.SettledAttempt = next.Result, next.ID
		}
		d = expect(t, f, r, Settle, OriginalOutcome)
		if d.Attempt != next.ID || d.Result != next.Result || d.Stage != stage {
			t.Fatal("settlement failed to select the current attempt after the original row was reconciled")
		}
	}
}

func TestT17NewAttemptBlocksOldSharedOutcome(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	old := attempt(&f, Closed)
	old.Cursor.Next = HostRequest
	old.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
	next := *old
	next.ID.Sequence++
	next.State, next.Cursor.Next, next.Result = Claimed, HostAttempt, Result{}
	f.Attempts = append(f.Attempts, next)
	r.Intent = Recover
	d := expect(t, f, r, Wait, EvidenceUnknown)
	if d.Attempt != next.ID || d.Needs != BoundAttemptOutcome || !d.Protection.TaskBusy {
		t.Fatal("recovery did not identify the superseding unresolved attempt")
	}
	slices.Reverse(f.Attempts)
	if expect(t, f, r, Wait, EvidenceUnknown) != d {
		t.Fatal("superseding unresolved attempt depends on slice order")
	}
	f.Attempts[0].Receipts = []Receipt{{ID: next.ID, Proof: Verified, Protocol: Fenced, Send: Sent}}
	d = expect(t, f, r, Settle, OriginalOutcome)
	if d.Attempt != next.ID || d.Stage != HostAttempt || d.Result.Send != Sent {
		t.Fatal("shared row ambiguity prevented exact attempt settlement")
	}
	f.Attempts[0].State, f.Attempts[0].Cursor.Next, f.Attempts[0].Result = Closed, Done, d.Result
	d = expect(t, f, r, Wait, EvidenceUnknown)
	if d.Attempt != old.ID || d.Needs != SharedRowOutcome {
		t.Fatal("latest completion was used to settle a stale shared cursor")
	}
}

func TestT17ArchivedSharedRowsRequireOriginalAttempt(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	old := attempt(&f, Closed)
	old.Cursor.Next, old.Result = Done, Result{Local: LocalLanded, Send: Sent}
	next := *old
	next.ID.Sequence++
	f.Attempts = append(f.Attempts, next)
	record := &f.Requests[0]
	record.State, record.Cursor.Next, record.Result = Archived, NodeLog, next.Result
	r.Intent = Recover
	for _, id := range []AttemptID{{}, old.ID} {
		record.SettledAttempt = id
		if d := expect(t, f, r, Wait, EvidenceUnknown); d.Needs != SharedRowOutcome || !d.Protection.TaskBusy {
			t.Fatal("archived outcome was allowed to settle without its applicable attempt")
		}
	}
	record.SettledAttempt = next.ID
	d := expect(t, f, r, Settle, OriginalOutcome)
	if d.Attempt != next.ID || d.Row != record.Cursor.Version || d.Stage != NodeLog {
		t.Fatal("settlement lost the exact archived outcome and node row")
	}
	record.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
	expect(t, f, r, Deny, EvidenceConflict)
	record.Result = next.Result
	f.Attempts[1].Cursor = record.Cursor
	expect(t, f, r, Settle, OriginalOutcome)
	f.Attempts[1].Cursor.Version++
	expect(t, f, r, Deny, EvidenceConflict)
}

func TestT16AndT18ClaimFences(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Facts, *Request, *Attempt)
		action Action
		reason Reason
	}{
		{"exclusive modern unclaimed", func(*Facts, *Request, *Attempt) {}, ClaimAndStart, UnclaimedAttempt},
		{"after claim", func(_ *Facts, _ *Request, a *Attempt) { a.State = Claimed }, Wait, EvidenceUnknown},
		{"old holder still active", func(_ *Facts, _ *Request, a *Attempt) { a.Writer = WriterMayAct }, Wait, OutstandingWriter},
		{"lease withdrawn", func(f *Facts, _ *Request, _ *Attempt) { f.Current.Lease = 0 }, Deny, CurrentAuthority},
		{"authorization epoch changed", func(f *Facts, _ *Request, _ *Attempt) { f.Current.Holder.Epoch++ }, Deny, CurrentAuthority},
		{"registered owner changed", func(_ *Facts, _ *Request, a *Attempt) { a.Cursor.Owner.Epoch++ }, Wait, ReconcileOriginal},
		{"STOP", func(f *Facts, _ *Request, _ *Attempt) { f.Current.Stop = true }, Deny, StopRequested},
		{"new input", func(f *Facts, _ *Request, _ *Attempt) { f.Current.Input.Digest = sha("e") }, Deny, CurrentInput},
		{"unknown input option", func(_ *Facts, r *Request, _ *Attempt) { r.Unsupported = true }, Deny, Unsupported},
		{"no protocol capability", func(f *Facts, _ *Request, _ *Attempt) { f.Current.FencedProtocol = false }, Deny, CurrentAuthority},
		{"legacy pending", func(_ *Facts, _ *Request, a *Attempt) { a.Protocol = Legacy }, Wait, EvidenceUnknown},
		{"unknown record enum", func(_ *Facts, _ *Request, a *Attempt) { a.State = AttemptState(99) }, Wait, EvidenceUnknown},
		{"missing attempt row version", func(_ *Facts, _ *Request, a *Attempt) { a.Cursor.Version = 0 }, Wait, EvidenceUnknown},
		{"unclear receipt during unclaimed", func(_ *Facts, _ *Request, a *Attempt) {
			a.Receipts = []Receipt{{ID: a.ID, Proof: Unreadable}}
		}, Wait, EvidenceUnknown},
		{"unclaimed but remote already met", func(_ *Facts, _ *Request, a *Attempt) {
			a.Observation = contains(a.ID.Delivery)
		}, Settle, OriginalOutcome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			a := attempt(&f, Unclaimed)
			tc.change(&f, &r, a)
			d := expect(t, f, r, tc.action, tc.reason)
			if d.Action == ClaimAndStart && (d.Attempt != a.ID || d.Row != a.Cursor.Version ||
				d.Versions != f.Current.Versions || d.Stage != HostAttempt) {
				t.Fatal("claim lacked exact attempt or current version")
			}
		})
	}
}

func TestT17SettlementOrderAndNewAttempt(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Claimed)
	a.Receipts = []Receipt{rejected(a.ID, FetchFirst)}
	for i, stage := range []Stage{HostRequest, NodeLog, ControlCommand} {
		prior := *a
		prior.ID.Sequence = uint64(i + 2)
		prior.ID.Request.ID = []string{"host-request", "node-request", "control-request"}[i]
		prior.ID.Request.Key = ""
		prior.State, prior.Result, prior.Cursor.Next = Closed, Result{Local: LocalLanded, Send: Sent}, stage
		prior.Receipts = nil
		f.Attempts = append(f.Attempts, prior)
		record := RequestRecord{ID: prior.ID.Request, Proof: Verified, Writer: WriterExcluded,
			State: Admitted, Phase: InProgress, Cursor: prior.Cursor, Origin: prior.ID.Delivery.LandingID}
		if stage != HostRequest {
			record.State, record.Result, record.SettledAttempt = Archived, prior.Result, prior.ID
		}
		f.Requests = append(f.Requests, record)
	}
	slices.Reverse(f.Attempts)
	for _, stage := range []Stage{HostAttempt, HostRequest, NodeLog, ControlCommand} {
		d := expect(t, f, r, Settle, OriginalOutcome)
		if d.Stage != stage {
			t.Fatalf("settlement stage = %v, want %v", d.Stage, stage)
		}
		for i := range f.Attempts {
			if f.Attempts[i].ID == d.Attempt {
				f.Attempts[i].State, f.Attempts[i].Cursor.Next, f.Attempts[i].Result = Closed, Done, d.Result
			}
		}
		for i := range f.Requests {
			record := &f.Requests[i]
			if stage != HostAttempt && record.ID == d.Request {
				record.State, record.Cursor.Next, record.Result, record.SettledAttempt = Archived, Done, d.Result, d.Attempt
			}
		}
	}
	f.Plan.NextAttempt.Sequence, f.Plan.MissingAttempt = 5, absent()
	expect(t, f, r, Wait, ReconcileOriginal)
	f.Requests[0].State, f.Requests[0].Cursor.Next = Archived, Done
	f.Requests[0].Result = Result{Local: LocalLanded, Send: Sent}
	r.Request.ID, r.Request.Key = "new-request-after-settlement", "new-key-after-settlement"
	next := f.Requests[0]
	next.ID, next.State, next.Cursor.Next, next.Result = r.Request, Admitted, HostRequest, Result{}
	next.Phase, next.Origin = Pristine, LandingID{}
	f.Requests = append(f.Requests, next)
	f.Plan.NextAttempt.Request = r.Request
	d := expect(t, f, r, RegisterSend, NewAttempt)
	if d.Attempt.Sequence != 5 || d.Protection.TaskBusy {
		t.Fatal("settlement did not converge to fresh preflight and registration")
	}
	f.Plan.NextAttempt.Sequence = 0
	expect(t, f, r, Deny, RemoteUnverified)
}
