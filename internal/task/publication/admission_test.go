package publication

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestT17SendAdmissionChecksEntireRequestHistory(t *testing.T) {
	for _, stage := range []Action{RegisterSend, ClaimAndStart} {
		for _, tc := range []struct {
			name     string
			nextSeq  uint64
			priorSeq uint64
			action   Action
			reason   Reason
		}{
			{"newer terminal attempt", 1, 2, Deny, EvidenceConflict},
			{"older terminal attempt", 2, 1, Wait, ReconcileOriginal},
		} {
			t.Run(string(stage)+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				f.Plan.NextAttempt.Sequence = tc.nextSeq
				reason := NewAttempt
				if stage == ClaimAndStart {
					attempt(&f, Unclaimed)
					reason = UnclaimedAttempt
				}
				expect(t, f, r, stage, reason)
				prior := Attempt{ID: f.Plan.NextAttempt, Proof: Verified, Protocol: Fenced,
					State: Closed, Writer: WriterExcluded, Result: Result{Local: LocalLanded, Send: Sent},
					Cursor: Cursor{Next: Done, Version: 32, Owner: f.Current.Holder}}
				prior.ID.Sequence = tc.priorSeq
				f.Attempts = append(f.Attempts, prior)

				d := expect(t, f, r, tc.action, tc.reason)
				slices.Reverse(f.Attempts)
				if got := expect(t, f, r, tc.action, tc.reason); got != d {
					t.Fatal("attempt order changed the decision")
				}
				if stage == ClaimAndStart && !d.Protection.TaskBusy {
					t.Fatal("stale unclaimed attempt lost task protection")
				}
			})
		}
	}
}

func TestT02SendRechecksCurrentTargetAgainstL(t *testing.T) {
	for _, stage := range []Action{RegisterSend, ClaimAndStart} {
		for _, tc := range []struct {
			name   string
			change func(*Plan)
			ok     bool
		}{
			{"exact L", func(*Plan) {}, true},
			{"verified successor of L", func(p *Plan) { p.Target, p.TargetHead = TargetContainsLanding, oid("9") }, true},
			{"pre-CAS ancestry only", func(p *Plan) { p.Target, p.TargetHead = TargetAdvanced, oid("9") }, false},
			{"forked target", func(p *Plan) { p.Target = TargetUnsafe }, false},
			{"target identity changed", func(p *Plan) { p.Target = TargetIdentityChanged }, false},
			{"unknown target", func(p *Plan) { p.Target = TargetUnknown }, false},
			{"unreadable history", func(p *Plan) { p.History = Unreadable }, false},
			{"ancestry attested for a different landing", func(p *Plan) { p.TargetWitness = oid("9") }, false},
			{"target head rolled back", func(p *Plan) { p.TargetHead = p.Previous }, false},
		} {
			t.Run(string(stage)+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				reason := NewAttempt
				if stage == ClaimAndStart {
					attempt(&f, Unclaimed)
					reason = UnclaimedAttempt
				}
				tc.change(&f.Plan)
				if !tc.ok {
					expect(t, f, r, Deny, TargetUnverified)
					return
				}
				if d := expect(t, f, r, stage, reason); d.Head != f.Landings[0].Head ||
					d.Attempt.Delivery.Head != d.Head || d.TargetHead != f.Plan.TargetHead {
					t.Fatal("send lost the distinction between the current target head and the authorized L")
				}
			})
		}
	}
}

func TestT03PreparedMainRetainsFallbackAdmissionGate(t *testing.T) {
	for _, stage := range []Action{UpdateTarget, Reaccept} {
		for _, tc := range []struct {
			name   string
			change func(*Facts)
			action Action
			reason Reason
		}{
			{"authorized original fallback", func(*Facts) {}, "", ""},
			{"revoked after preparation", func(f *Facts) { f.Plan.FallbackToMain = false }, Deny, LandingUnverified},
			{"unwitnessed original fallback", func(f *Facts) { f.Landings[1].Witness = Missing }, Wait, EvidenceUnknown},
			{"fallback designation missing", func(f *Facts) { f.Landings[1].Fallback = false }, Deny, LandingUnverified},
		} {
			t.Run(string(stage)+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				landed(&f, r)
				fallback := historicalFallback(&f)
				prepared(&f, r)
				f.Landings = append(f.Landings, fallback)
				f.Plan.FallbackToMain = true
				reason := PreparedLanding
				if stage == Reaccept {
					f.Plan.Target, f.Plan.TargetHead = TargetAdvanced, oid("9")
					reason = TargetMoved
				}
				tc.change(&f)
				if tc.action != "" {
					expect(t, f, r, tc.action, tc.reason)
					return
				}
				expect(t, f, r, stage, reason)
			})
		}
	}
}

func TestPresentRecordAndAbsenceSample(t *testing.T) {
	f, r := fixture()
	f.Plan.MissingLanding.Record = Contradictory
	expect(t, f, r, Deny, EvidenceConflict)
	landed(&f, r)
	f.Plan.MissingAttempt.Record = Contradictory
	expect(t, f, r, Deny, EvidenceConflict)

	for _, stage := range []Action{UpdateTarget, ClaimAndStart} {
		for _, tc := range []struct {
			name  string
			proof Quality
			ok    bool
		}{
			{"presence is sufficient", Unreadable, true},
			{"presence corroborated", Verified, true},
			{"presence disputes absence", Missing, false},
			{"contradictory", Contradictory, false},
		} {
			t.Run(string(stage)+"/"+tc.name, func(t *testing.T) {
				f, r := fixture()
				if stage == UpdateTarget {
					prepared(&f, r)
					f.Plan.MissingLanding.Record = tc.proof
				} else {
					landed(&f, r)
					attempt(&f, Unclaimed)
					f.Plan.MissingAttempt.Record = tc.proof
				}
				switch {
				case !tc.ok:
					expect(t, f, r, Deny, EvidenceConflict)
				case stage == UpdateTarget:
					expect(t, f, r, stage, PreparedLanding)
				default:
					expect(t, f, r, stage, UnclaimedAttempt)
				}
			})
		}
	}
}

func TestCandidateRefsMatchMainlineBindings(t *testing.T) {
	f, r := fixture()
	ordinary := "refs/heads/ato/" + string(r.Request.Task)
	retained := "refs/ato/workflow-products/" + string(r.Request.Task) + "/" + string(f.Plan.Landing.Product)
	for _, tc := range []struct {
		name, ref string
		ok        bool
	}{
		{"task branch", ordinary, true},
		{"retained product", retained, true},
		{"another task branch", "refs/heads/ato/" + string(taskID("2")), false},
		{"retained product of another task", "refs/ato/workflow-products/" + string(taskID("2")) + "/" + string(f.Plan.Landing.Product), false},
		{"another product within task", "refs/ato/workflow-products/" + string(r.Request.Task) + "/product-" + string(sha("9")), false},
		{"target branch used as candidate", mainRef, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.Plan.TaskRef.Ref = tc.ref
			if tc.ok {
				expect(t, f, r, PrepareLanding, NewLanding)
			} else {
				expect(t, f, r, Deny, AcceptanceRequired)
			}
		})
	}
	f.Plan.TaskRef.Ref, f.Plan.Landing.Ref = ordinary, retained
	expect(t, f, r, Deny, AcceptanceRequired)
}

func TestT02LocalOnlyAdmissionAndIndependentPush(t *testing.T) {
	f, r := fixture()
	bindArgs := func(q *Request, push bool) {
		t.Helper()
		args := ports.LandRequest{TaskID: q.Request.Task, Push: push, Key: &q.Request.Key}
		digest, err := contract.Digest(args.Arguments())
		if err != nil {
			t.Fatal(err)
		}
		q.Request.Digest = digest
	}
	r.Mode = LocalOnly
	bindArgs(&r, false)
	f.Requests[0].ID, f.Requests[0].Mode = r.Request, LocalOnly
	f.Plan.NextAttempt.Request = r.Request
	landed(&f, r)
	local := expect(t, f, r, Skip, LandedLocally)
	if local.Result != (Result{Local: LocalLanded, Send: NotSent}) || local.Attempt != (AttemptID{}) {
		t.Fatal("local-only request generated a delivery")
	}

	tampered := r
	tampered.Mode = Push
	expect(t, f, tampered, Deny, RequestConflict)
	f.Requests[0].Mode = 0
	expect(t, f, tampered, Deny, ModeUnverified)
	f.Requests[0].Mode = LocalOnly

	archive := &f.Requests[0]
	archive.State, archive.Result, archive.Cursor.Next, archive.Origin = Archived, local.Result, Done, local.Landing
	expect(t, f, r, Replay, ArchivedResult)
	expect(t, f, tampered, Deny, RequestConflict)
	bindArgs(&tampered, true)
	expect(t, f, tampered, Deny, RequestConflict)

	push := tampered
	push.Request.Key, push.Request.ID = "manual-push", "independent-invocation"
	admission := *archive
	admission.ID, admission.Mode, admission.State = push.Request, Push, Admitted
	admission.Phase, admission.Origin = Pristine, LandingID{}
	admission.Cursor.Next, admission.Cursor.Version, admission.Result = HostRequest, 14, Result{}
	f.Requests = append(f.Requests, admission)
	f.Plan.NextAttempt.Request = push.Request
	f.Plan.Target, f.Plan.TargetHead = TargetContainsLanding, oid("9")
	d := expect(t, f, push, RegisterSend, NewAttempt)
	if d.Request != push.Request || d.Origin != r.Request || d.Head != local.Head || d.TargetHead == d.Head {
		t.Fatal("independent push failed to reuse precisely the original local landing")
	}
	f.Plan.Preflight.Proof = Unreadable
	expect(t, f, push, Deny, RemoteUnverified)
}
