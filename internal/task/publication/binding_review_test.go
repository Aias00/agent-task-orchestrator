package publication

import (
	"fmt"
	"slices"
	"testing"
)

func TestUnboundArchiveRetainsLandingDelivery(t *testing.T) {
	for _, action := range []Action{RegisterSend, ClaimAndStart, Reaccept} {
		for _, result := range []Result{{Local: LocalLanded, Send: Sent}, {Local: LocalLanded, Send: Rejected, Rejection: FetchFirst}} {
			t.Run(fmt.Sprintf("%s/%d", action, result.Send), func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				switch action {
				case ClaimAndStart:
					attempt(&f, Unclaimed)
				case Reaccept:
					auditRejected(&f)
				}
				old := historicalArchive(f)
				old.Result = result
				id := old.SettledAttempt
				f.Requests = append(f.Requests, old)
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("compatible archive gave %s/%s", d.Action(), d.Reason())
				}
				f.Requests[1].SettledAttempt.Delivery.Remote = sha("9")
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatalf("known remote mismatch gave %s", d.Action())
				}
				f.Requests[1].SettledAttempt = AttemptID{}
				if d := inspectDecision(f, r); auditEffect(d.Action) || !d.Protection.TaskBusy {
					t.Fatalf("erasing the original attempt gave %s with protection %+v", d.Action, d.Protection)
				}
				receipt := Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: result.Send, Rejected: result.Rejection}
				f.Receipts = []Receipt{receipt}
				f.Receipts[0].ID.Request.ID, f.Receipts[0].ID.Request.Key = "third-request", "third-key"
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatal("another request supplied the missing archive binding")
				}
				f.Receipts[0] = receipt
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("exact original receipt gave %s/%s", d.Action(), d.Reason())
				}
				f.Requests[1].SettledAttempt = id
				f.Requests[1].SettledAttempt.Delivery.Remote = ""
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("exact receipt could not recover partial archive binding: %s/%s", d.Action(), d.Reason())
				}
				f.Requests[1].SettledAttempt.Sequence++
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatal("a different sequence supplied the missing binding")
				}
				f.Requests[1].SettledAttempt = id
				f.Requests[1].SettledAttempt.Run = ""
				f.Requests[1].SettledAttempt.Delivery.Remote = sha("9")
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatal("an exact receipt erased the archive's known remote conflict")
				}
				f.Requests[1].SettledAttempt = AttemptID{}
				f.Receipts[0].ID.Delivery.Remote = sha("9")
				if d := Decide(f, r); auditEffect(d.Action()) {
					t.Fatal("receipt supplied a conflicting remote")
				}
				f.Receipts = nil
				f.Requests[1].Origin.Ref = "refs/heads/unrelated"
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("archive for a different landing gave %s/%s", d.Action(), d.Reason())
				}
				f.Requests[1].Origin, f.Requests[1].Result.Send, f.Requests[1].Result.Rejection = old.Origin, NotSent, NoRejection
				if d := Decide(f, r); d.Action() != action {
					t.Fatalf("local-only archive gave %s/%s", d.Action(), d.Reason())
				}
			})
		}
	}
}

func TestUnclaimedObservationBindingSurvivesMissingFields(t *testing.T) {
	for _, mismatch := range []string{"head", "remote", "candidate", "ref"} {
		for _, cut := range []struct {
			name  string
			erase func(*RemoteObservation)
		}{
			{"none", func(*RemoteObservation) {}},
			{"head", func(o *RemoteObservation) { o.Delivery.Head = "" }},
			{"remote", func(o *RemoteObservation) { o.Delivery.Remote = "" }},
			{"candidate", func(o *RemoteObservation) { o.Delivery.Candidate = "" }},
			{"ref", func(o *RemoteObservation) { o.Delivery.Ref = "" }},
			{"input", func(o *RemoteObservation) { o.Delivery.Input = Input{} }},
			{"task", func(o *RemoteObservation) { o.Delivery.Task = "" }},
			{"repository", func(o *RemoteObservation) { o.Delivery.Repository = "" }},
			{"acceptance-run", func(o *RemoteObservation) { o.Delivery.AcceptanceRun = "" }},
			{"product", func(o *RemoteObservation) { o.Delivery.Product = "" }},
			{"base", func(o *RemoteObservation) { o.Delivery.Base = "" }},
			{"spec", func(o *RemoteObservation) { o.Delivery.Spec = "" }},
			{"tree", func(o *RemoteObservation) { o.Delivery.Tree = "" }},
			{"proof", func(o *RemoteObservation) { o.Proof = Unreadable }},
			{"history", func(o *RemoteObservation) { o.StableHistory = false }},
		} {
			t.Run(mismatch+"/"+cut.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				a := attempt(&f, Unclaimed)
				expect(t, f, r, ClaimAndStart, UnclaimedAttempt)
				a.Observation = contains(a.ID.Delivery)
				if d := expect(t, f, r, Settle, OriginalOutcome); d.Result.Send != TargetSatisfied {
					t.Fatal("verified observation did not account for the satisfied target")
				}
				switch mismatch {
				case "head":
					a.Observation.Delivery.Head = oid("9")
				case "remote":
					a.Observation.Delivery.Remote = sha("9")
				case "candidate":
					a.Observation.Delivery.Candidate = oid("9")
				case "ref":
					a.Observation.Delivery.Ref = "refs/heads/other"
				}
				cut.erase(&a.Observation)
				if cut.name != mismatch && cut.name != "proof" {
					assertProtected(t, expect(t, f, r, Deny, EvidenceConflict))
				} else {
					assertProtected(t, expect(t, f, r, Wait, EvidenceUnknown))
				}
			})
		}
	}
}

func TestPartialDetachedReceiptProtectsTaskWithoutPlan(t *testing.T) {
	for _, cut := range []struct {
		name  string
		erase func(*AttemptID)
	}{
		{"none", func(*AttemptID) {}},
		{"run", func(id *AttemptID) { id.Run = "" }},
		{"sequence", func(id *AttemptID) { id.Sequence = 0 }},
		{"holder", func(id *AttemptID) { id.Holder = Holder{} }},
	} {
		t.Run(cut.name, func(t *testing.T) {
			f, r := fixture()
			id := historicalArchive(f).SettledAttempt
			f.Plan, r.Intent = Plan{}, Observe
			receipt := Receipt{ID: id, Proof: Unreadable, Protocol: Fenced}
			cut.erase(&receipt.ID)
			q := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
			q.ID.ID, q.ID.Key, q.ID.Digest = "stop-request", "stop-key", sha("9")
			check := func(busy bool, stop StopAction) {
				t.Helper()
				if d := Decide(f, r); d.Protection().TaskBusy != busy {
					t.Fatalf("input protection = %+v, want busy=%t", d.Protection(), busy)
				}
				if d := DecideStop(f, f.Current.Versions, q, StopRecord{}); d.Action != stop {
					t.Fatalf("STOP = %s, want %s", d.Action, stop)
				}
			}
			f.Receipts = []Receipt{receipt, receipt}
			check(true, StopRetrySameKey)
			if cut.name != "none" {
				partialTerminal := receipt
				partialTerminal.Proof, partialTerminal.Send = Verified, NotSent
				f.Receipts = append(f.Receipts, partialTerminal)
				check(true, StopRetrySameKey)
			}
			f.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: NotSent}}
			check(false, StopUseTaskRules)
			receipt.ID.Request.Task, receipt.ID.Delivery.Task = taskID("2"), taskID("2")
			f.Receipts = []Receipt{receipt}
			check(false, StopUseTaskRules)
		})
	}
}

func TestLandingDeliveryAcrossRequestsWithoutPlan(t *testing.T) {
	for _, stage := range []Stage{HostRequest, NodeLog, ControlCommand, 0} {
		for _, source := range []string{"receipt", "attempt", "archive", "all"} {
			for _, mismatch := range []string{"head", "remote"} {
				t.Run(fmt.Sprintf("%d/%s/%s", stage, source, mismatch), func(t *testing.T) {
					f, r := recoveryFixture()
					l, record := &f.Landings[0], &f.Requests[0]
					id := f.Plan.NextAttempt
					id.Delivery.LandingID, id.Sequence = l.ID, 2
					old := historicalArchive(f)
					old.Origin, old.SettledAttempt.Delivery.LandingID = l.ID, l.ID
					f.Plan = Plan{}
					wantAction, wantReason := SyncCheckout, CheckoutNeedsSync
					if stage != 0 {
						l.Checkout.State, l.Checkout.Marker = CheckoutSynced, ""
						record.Cursor.Next, record.MissingSend = stage, Absence{}
						outcome := Result{Local: LocalLanded, Send: Sent}
						f.Attempts = []Attempt{{ID: id, Proof: Verified, Protocol: Fenced, State: Closed,
							Writer: WriterExcluded, Cursor: record.Cursor, Result: outcome}}
						if stage != HostRequest {
							record.State, record.Result, record.SettledAttempt = Archived, outcome, id
						}
						wantAction, wantReason = Settle, OriginalOutcome
					} else {
						// With no current plan, two otherwise independent histories
						// can still dispute the remote for the original checkout.
						f.Receipts = []Receipt{{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent}}
						record.MissingSend = Absence{}
					}
					addHistory := func() {
						if source == "receipt" || source == "all" {
							receipt := Receipt{ID: old.SettledAttempt, Proof: Verified, Protocol: Fenced, Send: Sent}
							f.Receipts = append(f.Receipts, receipt, receipt)
						}
						if source == "attempt" || source == "all" {
							a := Attempt{ID: old.SettledAttempt, Proof: Verified, Protocol: Fenced, State: Closed,
								Writer: WriterExcluded, Cursor: old.Cursor, Result: old.Result}
							f.Attempts = append(f.Attempts, a, a)
						}
						if source == "archive" || source == "all" {
							f.Requests = append(f.Requests, old, old)
						}
					}
					base := f
					addHistory()
					control := expect(t, f, r, wantAction, wantReason)
					f = base
					if source == "receipt" {
						f.Receipts = append(f.Receipts, Receipt{ID: old.SettledAttempt, Proof: Unreadable, Protocol: Fenced})
						if d := inspectDecision(f, r); d.Action == wantAction {
							t.Fatal("unresolved delivery under another request allowed the shared write")
						} else {
							assertProtected(t, d)
						}
						f.Receipts[len(f.Receipts)-1].ID.Delivery.Ref = "refs/heads/other"
						expect(t, f, r, wantAction, wantReason)
						f = base
					}
					if mismatch == "remote" {
						old.SettledAttempt.Delivery.Remote = sha("9")
					} else {
						old.SettledAttempt.Delivery.Head = oid("9")
					}
					addHistory()
					for i := 0; i < 2; i++ {
						assertProtected(t, expect(t, f, r, Deny, EvidenceConflict))
						slices.Reverse(f.Receipts)
						slices.Reverse(f.Attempts)
						slices.Reverse(f.Requests)
					}
					if stage != 0 {
						f.Attempts[0].State, f.Attempts[0].Cursor.Next, f.Attempts[0].Result = Claimed, HostAttempt, Result{}
						f.Receipts = append(f.Receipts, Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Sent})
						if d := expect(t, f, r, Settle, OriginalOutcome); d.Stage != HostAttempt || d.Attempt != id {
							t.Fatal("shared binding dispute blocked independent exact receipt")
						}
					}
					if stage != 0 && control.Stage != stage {
						t.Fatal("compatible history settled a different shared row")
					}
				})
			}
		}
	}
}

func TestLocalArchiveRequiresOriginalLandingForDownstreamRows(t *testing.T) {
	for _, stage := range []Stage{NodeLog, ControlCommand} {
		for _, tc := range []struct {
			name   string
			change func(*RequestRecord, *Landing)
		}{
			{"candidate", func(r *RequestRecord, _ *Landing) { r.Origin.Candidate = oid("9") }},
			{"input", func(r *RequestRecord, _ *Landing) { r.Origin.Input = Input{Revision: 3, Digest: sha("9")} }},
			{"target", func(r *RequestRecord, _ *Landing) { r.Origin.Ref = "refs/heads/other" }},
			{"no origin", func(r *RequestRecord, _ *Landing) { r.Origin = LandingID{} }},
			{"row version", func(_ *RequestRecord, l *Landing) { l.Row = 0 }},
			{"checkout", func(_ *RequestRecord, l *Landing) { l.Checkout.Proof = Unreadable }},
			{"local outcome unknown", func(r *RequestRecord, _ *Landing) { r.Result.Local = LocalUnknown }},
			{"local outcome empty", func(r *RequestRecord, _ *Landing) { r.Result.Local = LocalEmpty }},
		} {
			t.Run(fmt.Sprintf("%d/%s", stage, tc.name), func(t *testing.T) {
				f, r := recoveryFixture()
				f.Plan = Plan{}
				l, record := &f.Landings[0], &f.Requests[0]
				l.Checkout.State, l.Checkout.Marker = CheckoutSynced, ""
				record.State, record.Cursor.Next, record.Result = Archived, stage, Result{Local: LocalLanded, Send: NotSent}
				if d := expect(t, f, r, Settle, OriginalOutcome); d.Landing != l.ID || d.Head != l.Head ||
					d.LandingRow != l.Row || d.OriginRun != l.Run || d.Stage != stage {
					t.Fatal("archive lost its verified original landing")
				}
				tc.change(record, l)
				if d := inspectDecision(f, r); d.Action == Settle || d.Action == SyncCheckout {
					t.Fatalf("invalid original local evidence gave %s", d.Action)
				} else {
					assertProtected(t, d)
				}
			})
		}
	}
}

func TestPreparedLandingRejectsUnknownQuality(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for _, field := range []string{"witness", "checkout"} {
			t.Run(fmt.Sprintf("moved%t/%s", moved, field), func(t *testing.T) {
				f, r := fixture()
				prepared(&f, r)
				action, reason := UpdateTarget, PreparedLanding
				if moved {
					f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
					action, reason = Reaccept, TargetMoved
				}
				quality := &f.Landings[0].Witness
				if field == "checkout" {
					quality = &f.Landings[0].Checkout.Proof
				}
				for _, proof := range []Quality{Unreadable, Missing} {
					*quality = proof
					expect(t, f, r, action, reason)
				}
				*quality = Quality(99)
				if d := inspectDecision(f, r); auditEffect(d.Action) {
					t.Fatalf("unknown quality gave %s", d.Action)
				} else {
					assertProtected(t, d)
				}
			})
		}
	}
}
