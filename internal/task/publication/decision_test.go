package publication

import (
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func oid(value string) ports.GitOID { return ports.GitOID(strings.Repeat(value, 40)) }
func sha(value string) ports.SHA256 { return ports.SHA256(strings.Repeat(value, 64)) }
func run(value string) ports.RunID  { return ports.RunID("run-" + strings.Repeat(value, 32)) }
func taskID(value string) ports.TaskID {
	return ports.TaskID("task-" + strings.Repeat(value, 32))
}

func absent() Absence {
	return Absence{Record: Missing, Continuous: true, IntentBeforeIO: true, Exclusive: true, WriterExcluded: true}
}

func fixture() (Facts, Request) {
	scope := Scope{Repository: "fixture-repo", Task: taskID("1")}
	input := Input{Revision: 2, Digest: sha("1")}
	holder := Holder{Owner: "host", Epoch: 2}
	req := RequestID{Scope: scope, Actor: "operator", ID: "request-1", Key: "publish-1", Digest: sha("2")}
	r := Request{Intent: Publish, Request: req, Mode: Push, Continue: true}

	artifact := Artifact{Scope: scope, Spec: sha("3"), Base: oid("1"), AcceptanceRun: run("1"),
		Product: ports.ProductID("product-" + string(sha("4"))), Tree: oid("2"), Input: input}
	id := LandingID{Artifact: artifact, Candidate: oid("3"), Ref: mainRef}
	delivery := Delivery{LandingID: id, Head: oid("5"), Remote: sha("5")}
	attempt := AttemptID{Request: req, Delivery: delivery, Run: run("2"), Sequence: 1, Holder: holder}
	f := Facts{
		Access: Access{Scope: scope, Actor: req.Actor, ReadRepository: true, ReadRequest: true,
			ObserveBinding: true, WriteTask: true, WriteRepository: true, WriteNode: true,
			Settle: true, ControlTask: true},
		Current: Current{Versions: Versions{Task: 10, Control: 11, Lease: 12, Holder: holder},
			Run: run("2"), Input: input, Exclusive: true, FencedProtocol: true},
		Inventory: Verified, CheckoutID: "checkout-1",
		Requests: []RequestRecord{{ID: req, Proof: Verified, Writer: WriterExcluded, State: Admitted, Mode: Push,
			Phase: Pristine, Cursor: Cursor{Next: HostRequest, Version: 13, Owner: holder}}},
		Plan: Plan{Landing: id, TaskRef: TaskRefEvidence{Artifact: artifact, Ref: "refs/heads/ato/" + string(scope.Task),
			Expected: oid("1"), Commit: id.Candidate, Proof: Verified, Protocol: Fenced}, CheckoutID: "checkout-1",
			Owner: holder, Run: run("2"), Previous: oid("4"), TargetHead: oid("4"),
			Acceptance: AcceptanceEvidence{Artifact: artifact, Proof: Verified}, Checkout: Verified,
			History: Verified, Target: TargetExpected, MissingLanding: absent(),
			Preflight:   Preflight{Delivery: delivery, Proof: Verified, State: PreflightPassed},
			NextAttempt: attempt, MissingAttempt: absent(),
			Repair: Repair{Plan: sha("6"), Landing: id, Automatic: true, Continuation: Verified, MaxAttempts: 3}},
	}
	return f, r
}

func started(f *Facts, r Request, origin LandingID) {
	for i := range f.Requests {
		record := &f.Requests[i]
		if record.ID == r.Request {
			record.Phase, record.Origin, record.MissingStart = InProgress, origin, Absence{}
			record.Cursor.Version++
		}
	}
}

func landed(f *Facts, r Request) {
	p := f.Plan
	started(f, r, p.Landing)
	f.Plan.MissingLanding = Absence{}
	f.Plan.Target, f.Plan.TargetHead, f.Plan.TargetWitness = TargetLanded, p.Preflight.Delivery.Head, p.Preflight.Delivery.Head
	f.Landings = []Landing{{ID: p.Landing, Origin: r.Request, Run: p.Run, Proof: Verified,
		Protocol: Fenced, State: Updated, Writer: WriterExcluded, Row: 21, Previous: p.Previous,
		Head: p.Preflight.Delivery.Head, Shape: Linear, Witness: Verified,
		Checkout: Checkout{State: CheckoutUnneeded, Proof: Verified}}}
}

func prepared(f *Facts, r Request) {
	p := f.Plan
	started(f, r, p.Landing)
	f.Plan.MissingLanding = Absence{}
	f.Plan.Target, f.Plan.TargetHead, f.Plan.TargetWitness = TargetExpected, p.Previous, ""
	f.Landings = []Landing{{ID: p.Landing, Origin: r.Request, Run: p.Run, Proof: Verified,
		Protocol: Fenced, State: Prepared, Writer: WriterExcluded, Row: 21, Previous: p.Previous,
		Checkout: Checkout{ID: f.CheckoutID}, CASNotApplied: true}}
}

func historicalFallback(f *Facts) Landing {
	l := f.Landings[0]
	l.ID.Ref, l.Fallback = "refs/heads/trunk", true
	l.Origin.ID, l.Origin.Key = "fallback-request", "fallback-key"
	f.Requests[0].Phase, f.Requests[0].Origin = Pristine, LandingID{}
	return l
}

func attempt(f *Facts, phase AttemptState) *Attempt {
	f.Plan.MissingAttempt = Absence{}
	f.Attempts = []Attempt{{ID: f.Plan.NextAttempt, Proof: Verified, Protocol: Fenced, State: phase,
		Writer: WriterExcluded, Cursor: Cursor{Next: HostAttempt, Version: 31, Owner: f.Current.Holder}}}
	return &f.Attempts[0]
}

func rejected(id AttemptID, kind Rejection) Receipt {
	return Receipt{ID: id, Proof: Verified, Protocol: Fenced, Send: Rejected, Rejected: kind}
}

func expect(t *testing.T, f Facts, r Request, action Action, reason Reason) decisionView {
	t.Helper()
	got := inspectDecision(f, r)
	if got.Action != action || got.Reason != reason {
		t.Fatalf("got %s/%s, want %s/%s, protection %+v", got.Action, got.Reason, action, reason, got.Protection)
	}
	if repeat := inspectDecision(f, r); repeat != got {
		t.Fatalf("same sample changed decision from %s/%s to %s/%s", got.Action, got.Reason, repeat.Action, repeat.Reason)
	}
	return got
}

func TestT01T07Landing(t *testing.T) {
	type test struct {
		name   string
		setup  func(*Facts, *Request)
		action Action
		reason Reason
	}
	for _, tc := range []test{
		{"T01 nonempty", func(f *Facts, r *Request) { landed(f, *r) }, RegisterSend, NewAttempt},
		{"T01 empty with leading target", func(f *Facts, r *Request) {
			f.Plan.Empty, f.Plan.Target = true, TargetAdvanced
		}, Skip, EmptyProduct},
		{"T01 legacy witnessed empty", func(f *Facts, r *Request) {
			landed(f, *r)
			l := &f.Landings[0]
			l.Protocol, l.Shape, l.Head = Legacy, Equivalent, l.Previous
		}, Skip, EmptyProduct},
		{"T01 legacy missing no-op witness", func(f *Facts, r *Request) {
			landed(f, *r)
			l := &f.Landings[0]
			l.Protocol, l.Shape, l.Head, l.Witness = Legacy, Equivalent, l.Previous, Missing
		}, Wait, EvidenceUnknown},
		{"T02 modern witness missing", func(f *Facts, r *Request) {
			landed(f, *r)
			f.Landings[0].Witness = Missing
		}, Wait, EvidenceUnknown},
		{"T02 plan uses newer branch tip U", func(f *Facts, r *Request) {
			landed(f, *r)
			f.Plan.Preflight.Delivery.Head = oid("9")
			f.Plan.NextAttempt.Delivery = f.Plan.Preflight.Delivery
		}, Deny, RemoteUnverified},
		{"T03 proved fallback with separate main admission", func(f *Facts, r *Request) {
			landed(f, *r)
			f.Landings[0] = historicalFallback(f)
			f.Plan.FallbackToMain, f.Plan.MissingLanding = true, absent()
			f.Plan.Target, f.Plan.TargetHead, f.Plan.TargetWitness = TargetExpected, f.Plan.Previous, ""
		}, PrepareLanding, NewLanding},
		{"T03 fallback missing separate authorization", func(f *Facts, r *Request) {
			landed(f, *r)
			f.Landings[0] = historicalFallback(f)
			f.Plan.MissingLanding = absent()
			f.Plan.Target, f.Plan.TargetHead, f.Plan.TargetWitness = TargetExpected, f.Plan.Previous, ""
		}, Deny, LandingUnverified},
		{"T03 disputed original main witness", func(f *Facts, r *Request) {
			landed(f, *r)
			main := f.Landings[0]
			main.Witness = Contradictory
			f.Landings[0] = historicalFallback(f)
			f.Landings = append(f.Landings, main)
			f.Plan.FallbackToMain, f.Plan.MissingLanding = true, absent()
		}, Deny, EvidenceConflict},
		{"T04 exact checkout", func(f *Facts, r *Request) { prepared(f, *r) }, UpdateTarget, PreparedLanding},
		{"T04 checkout registration drift", func(f *Facts, r *Request) {
			prepared(f, *r)
			f.CheckoutID = "replacement-checkout"
		}, Deny, LandingUnverified},
		{"T04 attested path reused after preparation", func(f *Facts, r *Request) {
			prepared(f, *r)
			f.Plan.CheckoutID, f.CheckoutID = "replacement-checkout", "replacement-checkout"
		}, Deny, EvidenceConflict},
		{"T05 target advanced before CAS", func(f *Facts, r *Request) {
			prepared(f, *r)
			f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
		}, Reaccept, TargetMoved},
		{"T05 prepared alone cannot exclude CAS", func(f *Facts, r *Request) {
			prepared(f, *r)
			f.Plan.Target, f.Landings[0].CASNotApplied = TargetAdvanced, false
		}, Wait, AbsenceUnproven},
		{"T06 witnessed legal baseline", func(*Facts, *Request) {}, PrepareLanding, NewLanding},
		{"T06 missing real ancestry", func(f *Facts, _ *Request) { f.Plan.History = Unreadable }, Deny, TargetUnverified},
		{"T06 fork or identity change", func(f *Facts, _ *Request) { f.Plan.Target = TargetUnsafe }, Deny, TargetUnverified},
		{"T07 input and acceptance bound", func(*Facts, *Request) {}, PrepareLanding, NewLanding},
		{"T07 newer input", func(f *Facts, _ *Request) { f.Current.Input.Revision++ }, Deny, CurrentInput},
		{"T07 check or review gate failed", func(f *Facts, _ *Request) { f.Plan.Acceptance.Proof = Unreadable }, Deny, AcceptanceRequired},
		{"T07 unknown task-ref protocol", func(f *Facts, _ *Request) { f.Plan.TaskRef.Protocol = UnknownProtocol }, Deny, AcceptanceRequired},
		{"T07 positively identified legacy task-ref", func(f *Facts, _ *Request) { f.Plan.TaskRef.Protocol = Legacy }, PrepareLanding, NewLanding},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			tc.setup(&f, &r)
			d := expect(t, f, r, tc.action, tc.reason)
			switch d.Action {
			case UpdateTarget:
				if d.Previous == d.TaskExpected || d.Previous != f.Plan.Previous || d.Row != 21 ||
					d.Run == d.Landing.AcceptanceRun || d.Versions != f.Current.Versions {
					t.Fatal("target CAS lost its independent branch, run or row binding")
				}
			case RegisterSend:
				if d.Attempt.Delivery.Head != f.Landings[0].Head || d.Head == d.Landing.Candidate {
					t.Fatal("send failed to pin original L independently of C")
				}
			case Skip:
				if d.Result != (Result{Local: LocalEmpty, Send: NotSent}) || d.Attempt != (AttemptID{}) {
					t.Fatal("empty product generated a send")
				}
			}
		})
	}
}

func recoveryFixture() (Facts, Request) {
	f, r := fixture()
	landed(&f, r)
	l := &f.Landings[0]
	l.ID.Input = Input{}
	l.Checkout = Checkout{ID: f.CheckoutID, State: CheckoutPending, Proof: Verified,
		Base: oid("6"), OldTree: oid("7"), NewTree: oid("8"), Marker: "original-marker",
		LockOwner: f.Current.Holder}
	f.Requests[0].State, f.Requests[0].Origin = Reservation, l.ID
	f.Requests[0].MissingSend = absent()
	r.Intent, r.Continue = Recover, false
	return f, r
}

func TestT10SevenIntentRows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Facts, *Request)
		action Action
		reason Reason
	}{
		{"recover original", func(*Facts, *Request) {}, SyncCheckout, CheckoutNeedsSync},
		{"observe original", func(_ *Facts, r *Request) { r.Intent = Observe }, Watch, CheckoutNeedsSync},
		{"new publication", func(_ *Facts, r *Request) { r.Intent = Publish }, Deny, CheckoutNeedsSync},
		{"old writer", func(f *Facts, _ *Request) { f.Landings[0].Writer = WriterMayAct }, Wait, OutstandingWriter},
		{"revoked write", func(f *Facts, _ *Request) { f.Access.WriteRepository = false }, Deny, Unauthorized},
		{"overlapping edits", func(f *Facts, _ *Request) { f.Landings[0].Checkout.Overlap = true }, Deny, CheckoutConflict},
		{"resample after sync", func(f *Facts, _ *Request) {
			f.Landings[0].Checkout.State, f.Landings[0].Checkout.Marker = CheckoutSynced, ""
			f.Current.Task++
		}, Settle, OriginalOutcome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := recoveryFixture()
			tc.change(&f, &r)
			d := expect(t, f, r, tc.action, tc.reason)
			if d.Request != r.Request || d.Landing != f.Landings[0].ID || !d.Protection.TaskBusy ||
				d.Attempt != (AttemptID{}) {
				t.Fatal("decision lost its original operation or released protection")
			}
			if d.Action == SyncCheckout && (d.Row != f.Landings[0].Row || d.Versions != f.Current.Versions ||
				d.Checkout != f.Landings[0].Checkout || d.Previous != f.Landings[0].Previous) {
				t.Fatal("sync lost original marker, trees or recheck versions")
			}
			if d.Action == Settle && (d.Stage != HostRequest || d.Row != f.Requests[0].Cursor.Version ||
				d.Result != (Result{Local: LocalLanded, Send: NotSent}) || d.Versions != f.Current.Versions) {
				t.Fatal("sync completion must settle only the original successful local landing and unsent request")
			}
		})
	}

	f, r := recoveryFixture()
	f.Landings[0].Checkout.State, f.Landings[0].Checkout.Marker = CheckoutSynced, ""
	f.Requests[0].State, f.Requests[0].Cursor.Next = Archived, Done
	f.Requests[0].Result = Result{Local: LocalLanded, Send: NotSent}
	d := expect(t, f, r, Replay, ArchivedResult)
	if d.Protection.TaskBusy {
		t.Fatal("settled operation retained task protection")
	}
}

func TestMissingRecordProofsAreIndependent(t *testing.T) {
	for _, step := range []string{"target", "send", "reservation"} {
		for _, tc := range []struct {
			name   string
			weaken func(*Absence)
			gap    AbsenceGap
		}{
			{"complete", func(*Absence) {}, 0},
			{"record", func(a *Absence) { a.Record = Unreadable }, MissingRecordSample},
			{"history rolled back", func(a *Absence) { a.Continuous = false }, MissingContinuity},
			{"legacy lacks durable intent", func(a *Absence) { a.IntentBeforeIO = false }, MissingPriorIntent},
			{"no exclusion", func(a *Absence) { a.Exclusive = false }, MissingExclusion},
			{"old holder can cross boundary", func(a *Absence) { a.WriterExcluded = false }, MissingWriterFence},
		} {
			t.Run(step+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				var proof *Absence
				var action Action
				var reason Reason
				switch step {
				case "target":
					proof, action, reason = &f.Plan.MissingLanding, PrepareLanding, NewLanding
				case "send":
					landed(&f, r)
					proof, action, reason = &f.Plan.MissingAttempt, RegisterSend, NewAttempt
				case "reservation":
					f.Requests[0].State, f.Requests[0].MissingSend = Reservation, absent()
					f.Requests[0].Phase = 0
					r.Intent = Recover
					proof, action, reason = &f.Requests[0].MissingSend, Settle, OriginalOutcome
				}
				tc.weaken(proof)
				if tc.gap != 0 {
					action, reason = Deny, AbsenceUnproven
					if step == "reservation" {
						action, reason = Wait, EvidenceUnknown
					}
				}
				d := expect(t, f, r, action, reason)
				if d.MissingAbsence != tc.gap {
					t.Fatalf("reported gap = %v, want %v", d.MissingAbsence, tc.gap)
				}
			})
		}
	}
}

func TestPriorityAndOrderIndependence(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	a := attempt(&f, Claimed)
	a.Receipts = []Receipt{rejected(a.ID, NonFastForward), rejected(a.ID, FetchFirst)}
	a.Writer = WriterMayAct
	f.Current.Stop = true
	expect(t, f, r, Deny, EvidenceConflict)
	slices.Reverse(a.Receipts)
	expect(t, f, r, Deny, EvidenceConflict)
	f.Requests[0].State, f.Requests[0].Cursor.Next = Archived, Done
	f.Requests[0].Result = Result{Local: LocalLanded, Send: Sent}
	d := expect(t, f, r, Replay, ArchivedResult)
	if !d.Protection.TaskBusy {
		t.Fatal("replay cleared another attempt's restrictions")
	}
	r.Request.Digest = sha("9")
	expect(t, f, r, Deny, RequestConflict)
	f.Access.ReadRepository = false
	if d := expect(t, f, r, Deny, Unauthorized); d != (inspect(Decision{reason: Unauthorized})) {
		t.Fatal("unauthorized decision leaked sampled facts")
	}
	expect(t, Facts{}, Request{}, Deny, Unauthorized)
}

func TestT10PreparedButUnappliedOriginalReservation(t *testing.T) {
	f, r := fixture()
	prepared(&f, r)
	r.Intent = Recover
	record := &f.Requests[0]
	record.State, record.MissingSend, record.Origin = Reservation, absent(), f.Landings[0].ID
	f.Landings[0].CASNotApplied = false
	expect(t, f, r, Wait, EvidenceUnknown)

	f.Landings[0].CASNotApplied = true
	d := expect(t, f, r, Settle, OriginalOutcome)
	if d.Result != (Result{Send: NotSent}) || d.Landing != record.Origin || d.Stage != HostRequest {
		t.Fatal("settlement lost the original intent or claimed the task ref never moved")
	}
	record.State, record.Cursor.Next, record.Result = Archived, Done, d.Result
	if d := expect(t, f, r, Replay, ArchivedResult); d.Protection.TaskBusy {
		t.Fatal("archived unapplied intent left the task busy")
	}
}
