package publication

import (
	"slices"
	"testing"
)

func TestAdmissionTransitionsFromPristineToContinuation(t *testing.T) {
	f, r := fixture()
	admission := &f.Requests[0]
	expect(t, f, r, PrepareLanding, NewLanding)
	prepared(&f, r)
	expect(t, f, r, UpdateTarget, PreparedLanding)
	landed(&f, r)
	expect(t, f, r, RegisterSend, NewAttempt)
	a := attempt(&f, Unclaimed)
	claim := expect(t, f, r, ClaimAndStart, UnclaimedAttempt)
	if claim.RequestRow != admission.Cursor.Version || claim.Row != a.Cursor.Version ||
		claim.Attempt != a.ID || !claim.Protection.TaskBusy {
		t.Fatal("claim lost the current request or attempt binding")
	}

	for _, tc := range []struct {
		name   string
		phase  RequestPhase
		absent Absence
		action Action
		reason Reason
	}{
		{"pristine sample contradicts registration", Pristine, Absence{}, Deny, EvidenceConflict},
		{"pristine with absence proof", Pristine, absent(), Deny, EvidenceConflict},
		{"in progress with absence proof", InProgress, absent(), Deny, EvidenceConflict},
		{"unknown phase", 0, Absence{}, Wait, EvidenceUnknown},
		{"unknown phase with absence proof", 0, absent(), Deny, EvidenceConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admission.Phase, admission.MissingStart = tc.phase, tc.absent
			d := expect(t, f, r, tc.action, tc.reason)
			if !d.Protection.TaskBusy || d.Versions != (Versions{}) {
				t.Fatal("ambiguous admission granted a write or released protection")
			}
		})
	}

	admission.Phase, admission.MissingStart = InProgress, Absence{}
	q := r
	q.Continue = false
	expect(t, f, q, Wait, ReconcileOriginal)
	f.Access.WriteRepository = false
	expect(t, f, r, Deny, Unauthorized)
	f.Access.WriteRepository = true
	a.State = Claimed
	expect(t, f, r, Wait, EvidenceUnknown)
}

func TestSharedHostRequestRequiresCurrentAuthoritativeRow(t *testing.T) {
	for _, state := range []RequestState{Admitted, Reservation} {
		for _, tc := range []struct {
			name   string
			change func(*Facts)
			action Action
			reason Reason
		}{
			{"row matches", func(*Facts) {}, Settle, OriginalOutcome},
			{"row version advanced", func(f *Facts) { f.Requests[0].Cursor.Version++ }, Deny, EvidenceConflict},
			{"row owner replaced", func(f *Facts) { f.Requests[0].Cursor.Owner.Epoch++ }, Deny, EvidenceConflict},
			{"row already advanced to node", func(f *Facts) {
				row, send := &f.Requests[0], f.Attempts[0]
				row.State, row.Cursor.Next, row.Result, row.SettledAttempt = Archived, NodeLog, send.Result, send.ID
			}, Deny, EvidenceConflict},
			{"row missing", func(f *Facts) { f.Requests = nil }, Wait, EvidenceUnknown},
			{"row version unknown", func(f *Facts) { f.Requests[0].Cursor.Version = 0 }, Wait, EvidenceUnknown},
			{"row unreadable", func(f *Facts) { f.Requests[0].Proof = Unreadable }, Wait, OutstandingWriter},
			{"both projections stale", func(f *Facts) { f.Current.Holder.Epoch++ }, Deny, CurrentAuthority},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				a := attempt(&f, Closed)
				a.Result = Result{Local: LocalLanded, Send: Sent}
				f.Requests[0].State = state
				a.Cursor = f.Requests[0].Cursor
				r.Intent = Recover
				original := *a
				tc.change(&f)
				d := expect(t, f, r, tc.action, tc.reason)
				if !d.Protection.TaskBusy {
					t.Fatal("shared row lost task protection before settlement")
				}
				if d.Action == Settle && (d.Request != original.ID.Request || d.Attempt != original.ID ||
					d.Stage != HostRequest || d.Row != f.Requests[0].Cursor.Version ||
					d.Versions.Holder != f.Requests[0].Cursor.Owner) {
					t.Fatal("settlement lost the authoritative request row or exact attempt")
				}
			})
		}
	}
}

func TestLandingAbsenceDisputedByDeliveryHistory(t *testing.T) {
	for _, repairTarget := range []bool{false, true} {
		f, r := fixture()
		action, reason := PrepareLanding, NewLanding
		if repairTarget {
			f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
			action, reason = Reaccept, TargetMoved
		}
		d := expect(t, f, r, action, reason)
		historical := Attempt{ID: f.Plan.NextAttempt, Proof: Verified, Protocol: Fenced,
			State: Closed, Writer: WriterExcluded, Result: Result{Local: LocalLanded, Send: Sent},
			Cursor: Cursor{Next: Done, Version: 31, Owner: f.Current.Holder}}
		historical.ID.Request.ID, historical.ID.Request.Key = "historical-request", "historical-key"
		unrelated := historical
		unrelated.ID.Request.ID, unrelated.ID.Delivery.Ref = "other-branch-request", "refs/heads/other"
		f.Attempts = []Attempt{unrelated}
		if other := expect(t, f, r, action, reason); other != d {
			t.Fatal("delivery for a different landing affected this plan")
		}

		f.Attempts = append(f.Attempts, historical)
		for _, sameRequest := range []bool{false, true} {
			if sameRequest {
				historical.ID.Request = r.Request
				historical.ID.Sequence++
				f.Attempts[1] = historical
				started(&f, r, LandingID{})
			}
			conflict := expect(t, f, r, Deny, EvidenceConflict)
			if !conflict.Protection.TaskBusy || conflict.NextRound != 0 || conflict.Versions != (Versions{}) {
				t.Fatal("contradicted landing absence permitted a write or consumed repair budget")
			}
			slices.Reverse(f.Attempts)
			if expect(t, f, r, Deny, EvidenceConflict) != conflict {
				t.Fatal("historical landing conflict depended on attempt order")
			}
			slices.Reverse(f.Attempts)
		}
		f, r = fixture()
		if repairTarget {
			f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
		}
		archive := RequestRecord{ID: unrelated.ID.Request, State: Archived, Origin: f.Plan.Landing,
			Proof: Verified, Writer: WriterExcluded, Cursor: historical.Cursor, Result: historical.Result}
		f.Requests = append(f.Requests, archive)
		expect(t, f, r, Deny, EvidenceConflict)
	}
}

func TestCompletedCheckoutRetainsOriginalRequestBinding(t *testing.T) {
	for _, step := range []struct {
		action Action
		reason Reason
	}{
		{RegisterSend, NewAttempt},
		{ClaimAndStart, UnclaimedAttempt},
		{Reaccept, ExactRejection},
		{Reaccept, TargetMoved},
	} {
		t.Run(string(step.reason), func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			switch step.reason {
			case UnclaimedAttempt:
				attempt(&f, Unclaimed)
			case ExactRejection:
				a := attempt(&f, Closed)
				a.Cursor.Next = Done
				a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
				f.Plan.Repair.Rejection = a.ID
				f.Plan.Preflight.State, f.Plan.Preflight.Head = PreflightRepairableAdvance, oid("9")
			case TargetMoved:
				prepared(&f, r)
				f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
			}
			expect(t, f, r, step.action, step.reason)
			for _, mismatch := range []struct {
				name   string
				change func(*LandingID)
			}{
				{"candidate", func(id *LandingID) { id.Candidate = oid("9") }},
				{"product", func(id *LandingID) { id.Product = id.Product[:len(id.Product)-1] + "9" }},
				{"input", func(id *LandingID) { id.Input.Digest = sha("9") }},
				{"target", func(id *LandingID) { id.Ref = "refs/heads/other" }},
			} {
				t.Run(mismatch.name, func(t *testing.T) {
					origin := f.Landings[0].ID
					mismatch.change(&origin)
					f.Requests[0].Origin = origin
					d := expect(t, f, r, Deny, EvidenceConflict)
					if d.NextRound != 0 || d.Versions != (Versions{}) || !d.Protection.TaskBusy {
						t.Fatal("conflicting original binding granted a write or lost protection")
					}
				})
			}
		})
	}
}

func TestLandingScopeIsolationChecksBothBindings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Landing)
		action Action
		reason Reason
		busy   bool
	}{
		{"unrelated task", func(l *Landing) { l.ID.Task, l.Origin.Task = taskID("2"), taskID("2") }, PrepareLanding, NewLanding, false},
		{"foreign landing for current request", func(l *Landing) { l.ID.Task = taskID("2") }, Deny, EvidenceConflict, true},
		{"current landing for foreign request", func(l *Landing) { l.Origin.Task = taskID("2") }, Deny, EvidenceConflict, true},
		{"unknown landing scope", func(l *Landing) { l.ID.Scope = Scope{} }, Wait, OutstandingWriter, true},
		{"unknown origin scope", func(l *Landing) { l.Origin.Scope = Scope{} }, Wait, OutstandingWriter, true},
		{"both bindings lack repository", func(l *Landing) { l.ID.Repository, l.Origin.Repository = "", "" }, Wait, OutstandingWriter, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			source, _ := fixture()
			landed(&source, r)
			l := source.Landings[0]
			l.Checkout.ID, l.Writer = "different-checkout", WriterMayAct
			tc.change(&l)
			f.Landings = []Landing{l}
			d := expect(t, f, r, tc.action, tc.reason)
			if d.Protection.TaskBusy != tc.busy || d.Protection.CheckoutBusy {
				t.Fatal("scope mismatch or unrelated checkout produced incorrect protection")
			}
			stop := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
			want := StopUseTaskRules
			if tc.busy {
				want = StopRetrySameKey
			}
			if got := DecideStop(f, f.Current.Versions, stop, StopRecord{}); got.Action != want {
				t.Fatalf("STOP = %s, want %s", got.Action, want)
			}
		})
	}
}

func TestAttemptScopeIsolationChecksBothBindings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*AttemptID)
		action Action
		reason Reason
	}{
		{"unrelated task", func(*AttemptID) {}, PrepareLanding, NewLanding},
		{"partial same task", func(id *AttemptID) {
			id.Request.Task, id.Delivery.Task = taskID("1"), taskID("1")
			id.Request.Repository, id.Delivery.Repository = "", ""
		}, Wait, OutstandingWriter},
		{"partial current request with foreign delivery", func(id *AttemptID) {
			id.Request.Task, id.Request.Repository = taskID("1"), ""
		}, Deny, EvidenceConflict},
		{"partial current delivery with foreign request", func(id *AttemptID) {
			id.Delivery.Task, id.Delivery.Repository = taskID("1"), ""
		}, Deny, EvidenceConflict},
		{"current request with unknown delivery", func(id *AttemptID) {
			id.Request.Task, id.Delivery.Scope = taskID("1"), Scope{}
		}, Wait, OutstandingWriter},
		{"current delivery with unknown request", func(id *AttemptID) {
			id.Delivery.Task, id.Request.Scope = taskID("1"), Scope{}
		}, Wait, OutstandingWriter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			old := receiptCarrier(f)
			old.ID.Request.Task, old.ID.Delivery.Task = taskID("2"), taskID("2")
			old.Writer = WriterMayAct
			tc.change(&old.ID)
			f.Attempts = []Attempt{old}
			d := expect(t, f, r, tc.action, tc.reason)
			stop := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
			if tc.action == PrepareLanding {
				if d.Protection.TaskBusy || DecideStop(f, f.Current.Versions, stop, StopRecord{}).Action != StopUseTaskRules {
					t.Fatal("unrelated attempt blocked task controls")
				}
				return
			}
			assertProtected(t, d)
			if DecideStop(f, f.Current.Versions, stop, StopRecord{}).Action != StopRetrySameKey {
				t.Fatal("uncertain attempt released STOP protection")
			}
		})
	}
}
