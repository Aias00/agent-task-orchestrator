package publication

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestExplicitKeyRemainsBoundByHistory(t *testing.T) {
	for _, source := range []string{"landing", "send"} {
		for _, tc := range []struct {
			name    string
			oldRow  bool
			newRow  bool
			key     ports.RequestKey
			changed bool
			action  Action
			reason  Reason
		}{
			{"archive replay", true, false, "publish-1", false, Replay, ArchivedResult},
			{"archive with competing admission", true, true, "publish-1", false, Deny, RequestConflict},
			{"archive missing", false, true, "publish-1", false, Deny, RequestConflict},
			{"different arguments", false, true, "publish-1", true, Deny, RequestConflict},
			{"new key", false, true, "fresh-key", false, RegisterSend, NewAttempt},
			{"keyless", false, true, "", false, RegisterSend, NewAttempt},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				f, original := fixture()
				landed(&f, original)
				archive := f.Requests[0]
				archive.State, archive.Cursor.Next = Archived, Done
				archive.Result = Result{Local: LocalLanded, Send: NotSent}
				if source == "send" {
					a := attempt(&f, Closed)
					a.Cursor.Next, a.Result = Done, Result{Local: LocalLanded, Send: Sent}
					archive.Result, archive.SettledAttempt = a.Result, a.ID
					// The landing was shared with this send; only the send records its key.
					f.Landings[0].Origin.ID, f.Landings[0].Origin.Key = "local-only", "local-key"
					f.Plan.MissingAttempt = absent()
				}
				f.Requests = nil
				if tc.oldRow {
					f.Requests = append(f.Requests, archive)
				}
				q := original
				q.Request.ID, q.Request.Key = "new-invocation", tc.key
				if tc.changed {
					q.Request.Digest = sha("e")
				}
				if tc.newRow {
					admission := RequestRecord{ID: q.Request, Proof: Verified, Writer: WriterExcluded,
						State: Admitted, Phase: Pristine, Mode: Push, Cursor: Cursor{HostRequest, 40, f.Current.Holder}}
					f.Requests = append(f.Requests, admission)
				}
				f.Plan.NextAttempt.Request = q.Request
				d := expect(t, f, q, tc.action, tc.reason)
				slices.Reverse(f.Requests)
				if expect(t, f, q, tc.action, tc.reason) != d {
					t.Fatal("order of request rows changed the decision")
				}
				switch d.Action {
				case Replay:
					if d.Request != original.Request || d.Result != archive.Result {
						t.Fatal("replay did not use the original request result")
					}
				case Deny:
					if !d.Protection.TaskBusy || d.Versions != (Versions{}) {
						t.Fatal("competing admission lost protection or returned write preconditions")
					}
				case RegisterSend:
					f.Plan.Preflight.Proof = Unreadable
					expect(t, f, q, Deny, RemoteUnverified)
				}
			})
		}
	}
}

func TestReceiptHistorySurvivesMissingAttemptRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seq    uint64
		other  bool
		proof  Quality
		action Action
		reason Reason
	}{
		{"old sent receipt", 1, false, Verified, Wait, ReconcileOriginal},
		{"old unreadable receipt", 1, false, Unreadable, Wait, ReconcileOriginal},
		{"newer sent receipt", 3, false, Verified, Deny, EvidenceConflict},
		{"same slot sent receipt conflicts with unclaimed", 2, false, Verified, Deny, EvidenceConflict},
		{"current receipt is absent", 2, false, Missing, ClaimAndStart, UnclaimedAttempt},
		{"different request", 1, true, Verified, ClaimAndStart, UnclaimedAttempt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			landed(&f, r)
			f.Plan.NextAttempt.Sequence = 2
			a := attempt(&f, Unclaimed)
			expect(t, f, r, ClaimAndStart, UnclaimedAttempt)

			old := a.ID
			old.Sequence = tc.seq
			if tc.other {
				old.Request.ID, old.Request.Key = "other-request", "other-key"
			}
			a.Receipts = []Receipt{{ID: old, Proof: tc.proof, Protocol: Fenced, Send: Sent}}
			d := expect(t, f, r, tc.action, tc.reason)
			if !d.Protection.TaskBusy || d.Result != (Result{}) {
				t.Fatal("receipt history released the current attempt or supplied its result")
			}
			if tc.seq == 1 && !tc.other && tc.proof == Verified {
				original := *a
				original.ID, original.State, original.Cursor.Next = old, Closed, Done
				original.Result, original.Receipts = Result{Local: LocalLanded, Send: Sent}, nil
				f.Attempts = append(f.Attempts, original)
				expect(t, f, r, Wait, ReconcileOriginal)
				f.Attempts = f.Attempts[:1]
				f.Attempts[0].State = Claimed
				r.Intent = Recover
				expect(t, f, r, Wait, EvidenceUnknown)
				f.Attempts[0].Receipts = append(f.Attempts[0].Receipts, rejected(a.ID, FetchFirst))
				settled := expect(t, f, r, Settle, OriginalOutcome)
				if settled.Attempt != a.ID || settled.Stage != HostAttempt || settled.Result.Rejection != FetchFirst {
					t.Fatal("receipt for one attempt settled a different attempt")
				}
			}
		})
	}
}

func TestRegisterSendReconcilesRetainedReceiptUnderAnotherRow(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	f.Plan.NextAttempt.Sequence = 2
	prior := historicalArchive(f)
	container := Attempt{ID: prior.SettledAttempt, Proof: Verified, Protocol: Fenced, State: Closed,
		Writer: WriterExcluded, Cursor: prior.Cursor, Result: prior.Result}
	f.Attempts = []Attempt{container}
	expect(t, f, r, RegisterSend, NewAttempt)
	old := f.Plan.NextAttempt
	old.Sequence = 1
	f.Attempts[0].Receipts = []Receipt{{ID: old, Proof: Verified, Protocol: Fenced, Send: Sent}}
	expect(t, f, r, Wait, ReconcileOriginal)
	f.Attempts[0].Receipts[0].ID.Delivery.Remote = ""
	expect(t, f, r, Wait, EvidenceUnknown)
}

func TestSharedSettlementRequiresOriginalLandingBinding(t *testing.T) {
	for _, phase := range []struct {
		name  string
		stage Stage
		state RequestState
	}{
		{"admission", HostRequest, Admitted},
		{"reservation", HostRequest, Reservation},
		{"node log", NodeLog, Archived},
		{"control command", ControlCommand, Archived},
	} {
		for _, tc := range []struct {
			name   string
			change func(*LandingID)
			action Action
			reason Reason
		}{
			{"exact landing", func(*LandingID) {}, Settle, OriginalOutcome},
			{"candidate", func(l *LandingID) { l.Candidate = oid("9") }, Deny, EvidenceConflict},
			{"product", func(l *LandingID) { l.Product = "product-" + ports.ProductID(sha("9")) }, Deny, EvidenceConflict},
			{"input", func(l *LandingID) { l.Input.Digest = sha("9") }, Deny, EvidenceConflict},
			{"ref", func(l *LandingID) { l.Ref = "refs/heads/other" }, Deny, EvidenceConflict},
			{"partial binding", func(l *LandingID) { l.Candidate = "" }, Wait, EvidenceUnknown},
		} {
			t.Run(phase.name+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				a := attempt(&f, Closed)
				row := &f.Requests[0]
				row.State, row.Cursor.Next = phase.state, phase.stage
				a.Cursor, a.Result = row.Cursor, Result{Local: LocalLanded, Send: Sent}
				if phase.state == Archived {
					row.SettledAttempt, row.Result = a.ID, a.Result
				}
				r.Intent = Recover
				tc.change(&row.Origin)
				d := expect(t, f, r, tc.action, tc.reason)
				if !d.Protection.TaskBusy || d.Action == Settle && (d.Landing != a.ID.Delivery.LandingID ||
					d.Stage != phase.stage || d.Row != row.Cursor.Version) {
					t.Fatal("shared result lost its binding or outstanding protection")
				}
				// With the bad binding still present an exact receipt can settle its own row.
				a.State, a.Cursor.Next, a.Result = Claimed, HostAttempt, Result{}
				a.Receipts = []Receipt{{ID: a.ID, Proof: Verified, Protocol: Fenced, Send: Sent}}
				exact := expect(t, f, r, Settle, OriginalOutcome)
				if exact.Stage != HostAttempt || exact.Attempt != a.ID || exact.Landing != a.ID.Delivery.LandingID {
					t.Fatal("receipt did not settle the independently bound attempt")
				}
			})
		}
	}
}

func TestUnarchivedTerminalPayloadBlocksWrites(t *testing.T) {
	for _, step := range []struct {
		name   string
		setup  func(*Facts, *Request)
		action Action
		reason Reason
	}{
		{"register", func(f *Facts, r *Request) { landed(f, *r) }, RegisterSend, NewAttempt},
		{"claim", func(f *Facts, r *Request) { landed(f, *r); attempt(f, Unclaimed) }, ClaimAndStart, UnclaimedAttempt},
		{"repair", func(f *Facts, _ *Request) { f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9") }, Reaccept, TargetMoved},
		{"repair after rejection", func(f *Facts, r *Request) {
			landed(f, *r)
			a := attempt(f, Closed)
			a.Cursor.Next = Done
			a.Result = Result{Local: LocalLanded, Send: Rejected, Rejection: NonFastForward}
			f.Plan.Repair.Rejection = a.ID
			f.Plan.Preflight.State, f.Plan.Preflight.Head = PreflightRepairableAdvance, oid("9")
		}, Reaccept, ExactRejection},
		{"recover before start", func(f *Facts, r *Request) {
			f.Requests[0].MissingStart, r.Intent = absent(), Recover
		}, Settle, OriginalOutcome},
	} {
		t.Run(step.name, func(t *testing.T) {
			f, r := fixture()
			step.setup(&f, &r)
			expect(t, f, r, step.action, step.reason)
			row := &f.Requests[0]
			for _, tc := range []struct {
				result  Result
				attempt AttemptID
			}{
				{Result{Local: LocalLanded, Send: Sent}, AttemptID{}},
				{Result{}, f.Plan.NextAttempt},
				{Result{Local: LocalLanded, Send: Sent}, f.Plan.NextAttempt},
			} {
				row.Result, row.SettledAttempt = tc.result, tc.attempt
				d := expect(t, f, r, Deny, EvidenceConflict)
				if !d.Protection.TaskBusy || d.Versions != (Versions{}) || d.NextRound != 0 {
					t.Fatal("unarchived terminal payload released task protection or admitted a write")
				}
			}
		})
	}
}

func TestRequestScopeChecksEveryBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*RequestRecord)
		action Action
		reason Reason
	}{
		{"unrelated", func(*RequestRecord) {}, PrepareLanding, NewLanding},
		{"same task reservation without repository", func(r *RequestRecord) {
			r.ID.Task, r.ID.Repository = taskID("1"), ""
			r.State, r.Cursor.Next = Reservation, HostRequest
			r.Origin, r.SettledAttempt, r.Result = LandingID{}, AttemptID{}, Result{}
		}, Wait, OutstandingWriter},
		{"current owner foreign origin", func(r *RequestRecord) { r.ID.Task = taskID("1") }, Deny, EvidenceConflict},
		{"foreign owner current origin", func(r *RequestRecord) { r.Origin.Task = taskID("1") }, Deny, EvidenceConflict},
		{"foreign owner current attempt request", func(r *RequestRecord) { r.SettledAttempt.Request.Task = taskID("1") }, Deny, EvidenceConflict},
		{"foreign owner current attempt delivery", func(r *RequestRecord) { r.SettledAttempt.Delivery.Task = taskID("1") }, Deny, EvidenceConflict},
		{"unknown owner current origin", func(r *RequestRecord) {
			r.ID.Scope, r.Origin.Task, r.SettledAttempt = Scope{}, taskID("1"), AttemptID{}
		}, Wait, OutstandingWriter},
		{"foreign reservation current origin", func(r *RequestRecord) {
			r.Origin.Task, r.State, r.Cursor.Next = taskID("1"), Reservation, HostRequest
			r.Result, r.SettledAttempt = Result{}, AttemptID{}
		}, Deny, EvidenceConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := fixture()
			old := historicalArchive(f)
			old.ID.Task, old.Origin.Task = taskID("2"), taskID("2")
			old.SettledAttempt.Request.Task, old.SettledAttempt.Delivery.Task = taskID("2"), taskID("2")
			old.Writer = WriterMayAct
			tc.change(&old)
			f.Requests = append(f.Requests, old)
			d := expect(t, f, r, tc.action, tc.reason)
			slices.Reverse(f.Requests)
			if expect(t, f, r, tc.action, tc.reason) != d || d.Protection.TaskBusy != (tc.action != PrepareLanding) {
				t.Fatal("request scope decision depended on row order or lost task protection")
			}
			stop := StopRequest{ID: r.Request, ExpectedRun: f.Current.Run}
			want := StopRetrySameKey
			if tc.action == PrepareLanding {
				want = StopUseTaskRules
			}
			if got := DecideStop(f, f.Current.Versions, stop, StopRecord{}); got.Action != want {
				t.Fatalf("STOP = %s, want %s", got.Action, want)
			}
		})
	}
}

func historicalArchive(f Facts) RequestRecord {
	id := f.Plan.NextAttempt
	id.Request.ID, id.Request.Key = "old-request", "old-key"
	return RequestRecord{ID: id.Request, Origin: id.Delivery.LandingID, SettledAttempt: id,
		Proof: Verified, State: Archived, Writer: WriterExcluded, Phase: InProgress,
		Result: Result{Local: LocalLanded, Send: Sent}, Cursor: Cursor{Done, 41, f.Current.Holder}}
}

func TestArchivedAttemptBindingDisputesLandingAbsence(t *testing.T) {
	for _, repair := range []bool{false, true} {
		f, r := fixture()
		action, reason := PrepareLanding, NewLanding
		if repair {
			f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
			action, reason = Reaccept, TargetMoved
		}
		expect(t, f, r, action, reason)
		for _, tc := range []struct {
			name   string
			change func(*RequestRecord)
			action Action
			reason Reason
		}{
			{"different landing", func(r *RequestRecord) {
				r.Origin.Ref, r.SettledAttempt.Delivery.Ref = "refs/heads/other", "refs/heads/other"
			}, action, reason},
			{"only settled attempt", func(r *RequestRecord) { r.Origin = LandingID{} }, Deny, EvidenceConflict},
			{"both bindings", func(*RequestRecord) {}, Deny, EvidenceConflict},
			{"bindings disagree", func(r *RequestRecord) { r.Origin.Candidate = oid("9") }, Deny, EvidenceConflict},
			{"attempt belongs to another request", func(r *RequestRecord) { r.SettledAttempt.Request.ID = "different" }, Deny, EvidenceConflict},
			{"incomplete attempt", func(r *RequestRecord) {
				r.Origin, r.SettledAttempt.Delivery.Remote = LandingID{}, ""
			}, Wait, EvidenceUnknown},
		} {
			t.Run(string(reason)+"/"+tc.name, func(t *testing.T) {
				old := historicalArchive(f)
				tc.change(&old)
				sample := f
				sample.Requests = []RequestRecord{f.Requests[0], old}
				d := expect(t, sample, r, tc.action, tc.reason)
				if d.Action != action && (!d.Protection.TaskBusy || d.NextRound != 0) {
					t.Fatal("archived landing ambiguity released task protection or consumed repair budget")
				}
			})
		}
	}
}

func TestArchivedAttemptPreservesRemoteBinding(t *testing.T) {
	f, r := fixture()
	landed(&f, r)
	old := historicalArchive(f)
	old.Origin = LandingID{}
	f.Requests = append(f.Requests, old)
	expect(t, f, r, RegisterSend, NewAttempt)
	f.Plan.Preflight.Delivery.Remote = sha("9")
	f.Plan.NextAttempt.Delivery = f.Plan.Preflight.Delivery
	expect(t, f, r, Deny, RemoteUnverified)
}
