package publication

import "testing"

func TestT10CheckoutRequiresConsistentOriginalRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*LandingID)
	}{
		{"candidate", func(id *LandingID) { id.Candidate = oid("9") }},
		{"product", func(id *LandingID) { id.Product = id.Product[:len(id.Product)-1] + "9" }},
		{"input", func(id *LandingID) { id.Input = Input{Revision: 3, Digest: sha("9")} }},
		{"target", func(id *LandingID) { id.Ref = "refs/heads/other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := recoveryFixture()
			f.Plan = Plan{}
			expect(t, f, r, SyncCheckout, CheckoutNeedsSync)
			tc.change(&f.Requests[0].Origin)
			d := expect(t, f, r, Deny, EvidenceConflict)
			if !d.Protection.TaskBusy || d.Versions != (Versions{}) {
				t.Fatal("contradictory original binding allowed a write or released protection")
			}
		})
	}
}

func TestT10AdmittedUnknownPhaseRemainsRecoverable(t *testing.T) {
	f, r := fixture()
	r.Intent, r.Continue = Recover, false
	f.Current.Stop = true
	f.Access.WriteTask, f.Access.WriteRepository = false, false
	f.Plan = Plan{}
	expect(t, f, r, Watch, NoRecovery)
	record := &f.Requests[0]
	record.Phase, record.MissingSend = 0, absent()
	for _, tc := range []struct {
		name    string
		missing Absence
		gaps    AbsenceGap
	}{
		{"no start evidence", Absence{}, MissingRecordSample | MissingContinuity | MissingPriorIntent | MissingExclusion | MissingWriterFence},
		{"storage rollback", Absence{Missing, false, true, true, true}, MissingContinuity},
		{"no prior durable transition", Absence{Missing, true, false, true, true}, MissingPriorIntent},
		{"no exclusion", Absence{Missing, true, true, false, true}, MissingExclusion},
		{"old writer can start", Absence{Missing, true, true, true, false}, MissingWriterFence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record.MissingStart = tc.missing
			d := expect(t, f, r, Wait, EvidenceUnknown)
			if d.Request != r.Request || d.Stage != HostRequest || d.Row != record.Cursor.Version ||
				d.Needs != AdmissionPhase || d.MissingAbsence != tc.gaps || !d.Protection.TaskBusy {
				t.Fatal("recovery lost the admission row, evidence gaps, or protection")
			}
		})
	}
	record.MissingStart = absent()
	f.Current.Exclusive = false
	if d := expect(t, f, r, Wait, EvidenceUnknown); d.MissingAbsence != MissingExclusion {
		t.Fatal("admission recovery omitted the missing current exclusion")
	}
	f.Current.Exclusive = true
	f.Access.Settle = false
	expect(t, f, r, Deny, Unauthorized)
	f.Access.Settle = true
	record.Writer = WriterMayAct
	if d := expect(t, f, r, Wait, OutstandingWriter); d.Request != record.ID || d.Needs != WriterFence {
		t.Fatal("recovery lost the original admission when its writer could still act")
	}
	record.Writer = WriterExcluded
	withLanding, _ := fixture()
	landed(&withLanding, r)
	f.Landings = withLanding.Landings
	expect(t, f, r, Deny, EvidenceConflict)
	f.Landings = nil
	d := expect(t, f, r, Settle, OriginalOutcome)
	if d.Request != record.ID || d.Row != record.Cursor.Version || d.Result != (Result{Send: NotSent}) ||
		d.Attempt != (AttemptID{}) || !d.Protection.TaskBusy {
		t.Fatal("complete absence proof failed to settle only the original admission")
	}
	record.State, record.Cursor.Next, record.Result = Archived, Done, d.Result
	if d := expect(t, f, r, Replay, ArchivedResult); d.Protection.TaskBusy {
		t.Fatal("completed admission recovery retained protection")
	}
}

func TestT10SettlementRechecksOriginalLandingRecord(t *testing.T) {
	for _, tc := range []struct {
		name   string
		weaken func(*Landing)
	}{
		{"missing execution run", func(l *Landing) { l.Run = "" }},
		{"missing landing row", func(l *Landing) { l.Row = 0 }},
		{"unknown landing protocol", func(l *Landing) { l.Protocol = UnknownProtocol }},
		{"missing originating request id", func(l *Landing) { l.Origin.ID = "" }},
		{"different originating request", func(l *Landing) { l.Origin.ID, l.Origin.Key = "different-request", "different-key" }},
		{"different landing candidate", func(l *Landing) { l.ID.Candidate = oid("9") }},
		{"missing old target OID", func(l *Landing) { l.Previous = "" }},
		{"sync evidence reports overlapping changes", func(l *Landing) { l.Checkout.Overlap = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := recoveryFixture()
			l := &f.Landings[0]
			l.Checkout.State, l.Checkout.Marker = CheckoutSynced, ""
			d := expect(t, f, r, Settle, OriginalOutcome)
			if d.OriginRun != l.Run || d.LandingRow != l.Row || d.Result != (Result{Local: LocalLanded, Send: NotSent}) {
				t.Fatal("local settlement lost its original landing identity")
			}
			tc.weaken(l)
			if d := expect(t, f, r, Wait, EvidenceUnknown); d.Needs != OriginalState || !d.Protection.TaskBusy {
				t.Fatal("unverified landing lost its recovery binding or protection")
			}

			// An independent exact send receipt can still account for its own attempt.
			f.Requests[0].MissingSend = Absence{}
			a := attempt(&f, Claimed)
			a.ID.Delivery.LandingID = f.Requests[0].Origin
			a.Receipts = []Receipt{rejected(a.ID, NonFastForward)}
			if d := expect(t, f, r, Settle, OriginalOutcome); d.Attempt != a.ID || d.Stage != HostAttempt ||
				d.LandingRow != 0 || d.Result.Send != Rejected {
				t.Fatal("send receipt relied on invalid landing evidence")
			}
		})
	}
}

func TestT10ArchivedRequestCanRecoverEachDownstreamRow(t *testing.T) {
	f, r := recoveryFixture()
	f.Landings[0].Checkout.State, f.Landings[0].Checkout.Marker = CheckoutSynced, ""
	record := &f.Requests[0]
	d := expect(t, f, r, Settle, OriginalOutcome)
	if d.Stage != HostRequest || d.Row != record.Cursor.Version {
		t.Fatal("host request was not the first unsettled row")
	}
	record.State, record.Result = Archived, d.Result
	for _, stage := range []Stage{NodeLog, ControlCommand, Done} {
		record.Cursor.Next = stage
		record.Cursor.Version++
		f.Current.Task++
		for _, intent := range []Intent{Publish, Observe} {
			q := r
			q.Intent = intent
			replay := expect(t, f, q, Replay, ArchivedResult)
			if replay.Result != record.Result || replay.Protection.TaskBusy != (stage != Done) ||
				replay.Versions != (Versions{}) || replay.Stage != 0 {
				t.Fatal("public replay advanced a row or released downstream protection")
			}
		}
		if stage == Done {
			expect(t, f, r, Replay, ArchivedResult)
			break
		}

		another := r
		another.Request.ID = "different-invocation"
		expect(t, f, another, Replay, ArchivedResult)

		f.Access.Settle = false
		expect(t, f, r, Deny, Unauthorized)
		f.Access.Settle = true
		d := expect(t, f, r, Settle, OriginalOutcome)
		if d.Request != record.ID || d.Stage != stage || d.Row != record.Cursor.Version ||
			d.Result != record.Result || d.Versions != f.Current.Versions || !d.Protection.TaskBusy {
			t.Fatal("recovery lost the next authoritative row, the original result, or protection")
		}
	}
}

func TestT16UnclaimedRecoveryWithStopAndRevokedPublication(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Unclaimed)
	expect(t, f, r, ClaimAndStart, UnclaimedAttempt)
	f.Current.Stop = true
	expect(t, f, r, Deny, StopRequested)
	f.Access.WriteTask, f.Access.WriteRepository = false, false
	expect(t, f, r, Deny, Unauthorized)

	r.Intent = Observe
	expect(t, f, r, Watch, EvidenceUnknown)
	r.Intent = Recover
	// Recovery targets the original attempt even without a current send plan.
	f.Plan = Plan{}
	f.Access.Settle = false
	expect(t, f, r, Deny, Unauthorized)
	f.Access.Settle = true
	d := expect(t, f, r, Settle, OriginalOutcome)
	if d.Attempt != a.ID || d.Stage != HostAttempt || d.Row != a.Cursor.Version ||
		d.Result != (Result{Local: LocalLanded, Send: NotSent}) || !d.Protection.TaskBusy {
		t.Fatal("unclaimed attempt did not converge on its own confirmed unsent result")
	}

	a.State, a.Result, a.Cursor.Next = Closed, d.Result, HostRequest
	record := &f.Requests[0]
	record.Cursor.Version++
	a.Cursor = record.Cursor
	d = expect(t, f, r, Settle, OriginalOutcome)
	if d.Stage != HostRequest || d.Row != a.Cursor.Version || d.Result != a.Result {
		t.Fatal("resample did not advance to settlement of the host request")
	}
	a.Cursor.Next = Done
	record.State, record.Result, record.Cursor.Next = Archived, d.Result, Done
	if d := expect(t, f, r, Replay, ArchivedResult); d.Protection.TaskBusy {
		t.Fatal("completed unsent recovery failed to release task protection")
	}
}

func TestT16RecoveryOfUnclaimedNeedsPhaseAndExclusion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Facts, *Request, *Attempt)
		reason Reason
		need   EvidenceNeeded
		gap    AbsenceGap
	}{
		{"legacy pending", func(_ *Facts, _ *Request, a *Attempt) { a.Protocol = Legacy }, EvidenceUnknown, BoundAttemptOutcome, 0},
		{"old writer still active", func(_ *Facts, _ *Request, a *Attempt) { a.Writer = WriterMayAct }, OutstandingWriter, WriterFence, 0},
		{"exclusion not established", func(f *Facts, _ *Request, _ *Attempt) { f.Current.Exclusive = false }, EvidenceUnknown, BoundAttemptOutcome, MissingExclusion},
		{"claim may have been consumed", func(_ *Facts, _ *Request, a *Attempt) { a.State = Claimed }, EvidenceUnknown, BoundAttemptOutcome, 0},
		{"different original request", func(_ *Facts, r *Request, _ *Attempt) { r.Request.ID, r.Request.Key = "other-invocation", "other-key" }, EvidenceUnknown, BoundAttemptOutcome, 0},
		{"contradictory sample", func(f *Facts, _ *Request, _ *Attempt) { f.Plan.MissingAttempt.Record = Contradictory }, EvidenceUnknown, BoundAttemptOutcome, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			a := attempt(&f, Unclaimed)
			r.Intent = Recover
			expect(t, f, r, Settle, OriginalOutcome)
			tc.change(&f, &r, a)
			d := expect(t, f, r, Wait, tc.reason)
			if d.Attempt != a.ID || !d.Protection.TaskBusy || d.Needs != tc.need || d.MissingAbsence != tc.gap {
				t.Fatal("ambiguous claim state failed to identify the attempt and missing evidence")
			}
		})
	}
}
