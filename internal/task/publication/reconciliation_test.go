package publication

import (
	"slices"
	"testing"
)

// Retained receipts may be sampled with a different row after their original
// attempt row has been pruned. Use a distinct request and landing for that row.
func receiptCarrier(f Facts, receipts ...Receipt) Attempt {
	old := historicalArchive(f)
	old.SettledAttempt.Delivery.Ref = "refs/heads/other"
	return Attempt{ID: old.SettledAttempt, Proof: Verified, Protocol: Fenced, State: Closed,
		Writer: WriterExcluded, Cursor: old.Cursor, Result: old.Result, Receipts: receipts}
}

func TestPartialReceiptRetainsOriginalRequestProtection(t *testing.T) {
	for _, phase := range []struct {
		name   string
		setup  func(*Facts)
		action Action
		reason Reason
	}{
		{"register", func(*Facts) {}, RegisterSend, NewAttempt},
		{"claim", func(f *Facts) { attempt(f, Unclaimed) }, ClaimAndStart, UnclaimedAttempt},
		{"repair", func(f *Facts) {
			a := attempt(f, Closed)
			a.Cursor.Next = Done
			a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
			f.Plan.Repair.Rejection = a.ID
			f.Plan.Preflight.State, f.Plan.Preflight.Head = PreflightRepairableAdvance, oid("9")
		}, Reaccept, ExactRejection},
	} {
		for _, tc := range []struct {
			name   string
			weaken func(*AttemptID)
		}{
			{"argument digest", func(id *AttemptID) { id.Request.Digest = "" }},
			{"explicit key", func(id *AttemptID) { id.Request.Key = "" }},
			{"command", func(id *AttemptID) { id.Request.Command = "" }},
			{"internal request ID", func(id *AttemptID) { id.Request.ID = "" }},
		} {
			t.Run(phase.name+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				r.Request.Command = "original-command"
				f.Requests[0].ID, f.Plan.NextAttempt.Request = r.Request, r.Request
				landed(&f, r)
				f.Plan.NextAttempt.Sequence = 2
				phase.setup(&f)
				dec := expect(t, f, r, phase.action, phase.reason)
				id := f.Plan.NextAttempt
				id.Sequence = 1
				old := Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}
				tc.weaken(&old.ID)
				f.Attempts = append(f.Attempts, receiptCarrier(f, old))
				assertProtected(t, expect(t, f, r, Wait, EvidenceUnknown))
				slices.Reverse(f.Attempts)
				assertProtected(t, expect(t, f, r, Wait, EvidenceUnknown))

				unrelated := &f.Attempts[0].Receipts[0].ID.Request
				unrelated.ID, unrelated.Key = "another-request", "another-key"
				if got := expect(t, f, r, phase.action, phase.reason); got != dec {
					t.Fatal("unrelated receipt affected the decision")
				}
			})
		}
	}
}

func TestT10RetainedReceiptDefeatsMissingSend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		weaken func(*AttemptID)
		action Action
		reason Reason
	}{
		{"complete receipt", func(*AttemptID) {}, Deny, EvidenceConflict},
		{"remote omitted", func(id *AttemptID) { id.Delivery.Remote = "" }, Wait, EvidenceUnknown},
		{"generation omitted", func(id *AttemptID) { id.Holder.Epoch = 0 }, Wait, EvidenceUnknown},
		{"sequence omitted", func(id *AttemptID) { id.Sequence = 0 }, Wait, EvidenceUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := recoveryFixture()
			l := &f.Landings[0]
			l.Checkout.State, l.Checkout.Marker = CheckoutSynced, ""
			original := expect(t, f, r, Settle, OriginalOutcome)
			if original.Result != (Result{Local: LocalLanded, Send: NotSent}) ||
				original.Request != r.Request || original.Stage != HostRequest || original.LandingRow != l.Row {
				t.Fatal("recovery did not account for the original local landing")
			}

			id := f.Plan.NextAttempt
			id.Delivery.LandingID = l.ID
			receipt := Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}
			tc.weaken(&receipt.ID)
			f.Attempts = []Attempt{receiptCarrier(f, receipt)}
			assertProtected(t, expect(t, f, r, tc.action, tc.reason))

			f.Requests[0].MissingSend = Absence{}
			exact := Attempt{ID: id, Proof: Verified, Protocol: Fenced, State: Claimed, Writer: WriterExcluded,
				Cursor:   Cursor{Next: HostAttempt, Version: 31, Owner: f.Current.Holder},
				Receipts: []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}}}
			f.Attempts = append(f.Attempts, exact)
			d := expect(t, f, r, Settle, OriginalOutcome)
			if d.Attempt != id || d.Stage != HostAttempt || d.Row != exact.Cursor.Version || d.Result.Send != Sent {
				t.Fatal("unknown history obscured the independent exact receipt")
			}
		})
	}
}

func TestPartialReceiptBlocksInferredUnsentAtOtherBoundaries(t *testing.T) {
	for _, phase := range []struct {
		name  string
		setup func(*Facts, Request)
	}{
		{"admission", func(f *Facts, _ Request) { f.Requests[0].MissingStart = absent() }},
		{"unclaimed", func(f *Facts, r Request) { landed(f, r); attempt(f, Unclaimed) }},
	} {
		t.Run(phase.name, func(t *testing.T) {
			f, r := fixture()
			r.Intent = Recover
			phase.setup(&f, r)
			expect(t, f, r, Settle, OriginalOutcome)
			id := f.Plan.NextAttempt
			id.Request.Digest = ""
			f.Attempts = append(f.Attempts, receiptCarrier(f, Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}))
			assertProtected(t, expect(t, f, r, Wait, EvidenceUnknown))
		})
	}
}

func TestPreparedTargetChecksReceiptPresenceBeforeTerminalOutcome(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			change func(*Receipt)
			action Action
			reason Reason
		}{
			{"terminal", func(*Receipt) {}, Deny, EvidenceConflict},
			{"unknown outcome", func(r *Receipt) { r.Send = SendUnknown }, Wait, EvidenceUnknown},
			{"legacy outcome", func(r *Receipt) { r.Protocol = Legacy }, Wait, EvidenceUnknown},
			{"unreadable", func(r *Receipt) { r.Proof = Unreadable }, Wait, EvidenceUnknown},
			{"partial landing", func(r *Receipt) { r.ID.Delivery.Candidate = "" }, Wait, EvidenceUnknown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, r := fixture()
				prepared(&f, r)
				action, reason := UpdateTarget, PreparedLanding
				if moved {
					f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
					action, reason = Reaccept, TargetMoved
				}
				expect(t, f, r, action, reason)
				id := f.Plan.NextAttempt
				id.Request.ID, id.Request.Key = "receipt-request", "receipt-key"
				receipt := Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}
				tc.change(&receipt)
				f.Attempts = []Attempt{receiptCarrier(f, receipt)}
				assertProtected(t, expect(t, f, r, tc.action, tc.reason))
				f.Attempts[0].Receipts[0].ID.Delivery.Ref = "refs/heads/different"
				expect(t, f, r, action, reason)
			})
		}
	}
}

func TestUnboundRetainedReceiptHoldsArchivedSharedRows(t *testing.T) {
	for _, stage := range []Stage{NodeLog, ControlCommand} {
		f, r := fixture()
		landed(&f, r)
		f.Plan.MissingAttempt = Absence{}
		r.Intent = Recover
		row := &f.Requests[0]
		row.State, row.Cursor.Next, row.Result = Archived, stage, Result{Local: LocalLanded, Send: NotSent}
		expect(t, f, r, Settle, OriginalOutcome)

		id := f.Plan.NextAttempt
		receipt := Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}
		f.Attempts = []Attempt{receiptCarrier(f, receipt)}
		assertProtected(t, expect(t, f, r, Wait, EvidenceUnknown))
		row.SettledAttempt = id
		assertProtected(t, expect(t, f, r, Deny, EvidenceConflict))
		row.Result.Send = Sent
		assertProtected(t, expect(t, f, r, Wait, EvidenceUnknown))

		f.Attempts = append(f.Attempts, Attempt{ID: id, Proof: Verified, Protocol: Fenced, State: Closed,
			Writer: WriterExcluded, Cursor: Cursor{Next: Done, Version: 31, Owner: f.Current.Holder}, Result: row.Result})
		bound := expect(t, f, r, Settle, OriginalOutcome)
		slices.Reverse(f.Attempts)
		if bound.Attempt != id || bound.Row != row.Cursor.Version || bound.Stage != stage || bound.Result != row.Result ||
			expect(t, f, r, Settle, OriginalOutcome) != bound {
			t.Fatal("complete binding failed to converge on the original shared row")
		}
	}
}

func TestSharedRowsCheckWitnessedDeliveryWithoutCurrentPlan(t *testing.T) {
	for _, stage := range []Stage{HostRequest, NodeLog, ControlCommand} {
		for _, tc := range []struct {
			name   string
			change func(*Delivery)
		}{
			{"landed OID", func(d *Delivery) { d.Head = oid("9") }},
			{"remote", func(d *Delivery) { d.Remote = sha("9") }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				a := attempt(&f, Closed)
				f.Landings[0].Remote = a.ID.Delivery.Remote
				row := &f.Requests[0]
				row.Cursor.Next = stage
				a.Cursor, a.Result = row.Cursor, Result{Local: LocalLanded, Send: Sent}
				if stage != HostRequest {
					row.State, row.Result, row.SettledAttempt = Archived, a.Result, a.ID
				}
				f.Plan, r.Intent = Plan{}, Recover
				expect(t, f, r, Settle, OriginalOutcome)
				tc.change(&a.ID.Delivery)
				if stage != HostRequest {
					row.SettledAttempt = a.ID
				}
				assertProtected(t, expect(t, f, r, Deny, EvidenceConflict))
				if stage != HostRequest {
					a.Cursor.Next = Done
					assertProtected(t, expect(t, f, r, Deny, EvidenceConflict))
				}

				a.State, a.Cursor.Next, a.Result = Claimed, HostAttempt, Result{}
				a.Receipts = []Receipt{{ID: a.ID, Proof: Verified, Protocol: Fenced, Send: Sent}}
				d := expect(t, f, r, Settle, OriginalOutcome)
				if d.Attempt != a.ID || d.Stage != HostAttempt || d.Result.Send != Sent || !d.Protection.TaskBusy {
					t.Fatal("shared-row conflict blocked or altered the exact attempt settlement")
				}
			})
		}
	}
}

func assertProtected(t *testing.T, d decisionView) {
	t.Helper()
	if !d.Protection.TaskBusy || d.Versions != (Versions{}) || d.Result != (Result{}) || d.NextRound != 0 {
		t.Fatal("unresolved evidence returned write preconditions or released protection")
	}
}
