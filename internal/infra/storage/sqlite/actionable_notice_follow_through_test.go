package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestActionableNoticeFollowThroughClusterLateReview(t *testing.T) {
	ctx := t.Context()
	s := noticeController(t)
	runA := ports.RunID("run-00000000000000000000000000000001")
	runB := ports.RunID("run-00000000000000000000000000000002")
	p, caller := noticeParentWithQuestion(t, "cluster", "blocked", "codex", runA, "request-00000000000000000000000000000001")
	p.Notifications = nil
	node := p.Nodes["verify"]
	delete(node, "action_items")
	delete(node, "notice_evidence")
	update := func(run ports.RunID, state string, reason ports.ErrorCode) {
		t.Helper()
		must(t, node.Set("run_id", run))
		must(t, node.Set("state", state))
		must(t, node.Set("state_at", time.Now().UTC()))
		must(t, node.Set("error", reason))
		must(t, p.State.Set("nodes", p.Nodes))
		var err error
		p.Children[0], err = p.Child("verify")
		must(t, err)
	}
	update(runA, "blocked", "REVIEW_BLOCKED")
	p.CaptureParentNotifications(fixtureCodec{}, time.Now())
	seedDecisionParent(t, s, p)
	box := record.ParentOutbox{Store: s}
	pending, err := box.Pending(ctx)
	must(t, err)
	if len(pending) != 1 {
		t.Fatalf("missing review notice: %+v", pending)
	}
	claim, err := box.Claim(ctx, pending[0])
	must(t, err)
	if claim == nil {
		t.Fatal("review notice was not claimed by sender")
	}
	attempt, err := box.Begin(ctx, *claim, nil)
	must(t, err)
	if attempt == nil {
		t.Fatal("review notice never reached send intent")
	}
	receipt := ports.QueueReceipt{AttemptID: attempt.AttemptID, Binding: attempt.Binding, Target: *attempt.Notice.Target, MessageID: observerReceipt}
	ok, err := box.Finish(ctx, *attempt, receipt)
	must(t, err)
	if !ok {
		t.Fatal("initial send receipt was not accepted")
	}
	rows, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
	must(t, err)
	if len(rows) != 1 || rows[0].State != ports.FollowPending || rows[0].Reason != "REVIEW_BLOCKED" ||
		rows[0].Delivery == nil || rows[0].Delivery.State != ports.NoticeSent {
		t.Fatalf("current delivery and handling were not distinct: %+v", rows)
	}
	original := rows[0]
	replace := func(run ports.RunID, state string, reason ports.ErrorCode) {
		t.Helper()
		update(run, state, reason)
		must(t, s.transaction(ctx, true, func(tx controllerTx) error {
			current, err := s.parent(ctx, tx, p.Task.ID)
			if err != nil {
				return err
			}
			current.State, current.Nodes, current.Children = p.State, p.Nodes, p.Children
			return s.saveParent(ctx, tx, current.Parent)
		}))
	}
	replace(runB, "running", "")
	waiting, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
	must(t, err)
	if len(waiting) != 0 {
		t.Fatalf("running replacement inherited an old inbox item: %+v", waiting)
	}
	stale := ports.ReceiptAckRequest{ParentID: p.Task.ID, Key: "late-review",
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowTakeover, Occurrence: original.ID}}
	if _, err = s.AcknowledgeReceipt(ctx, caller.Principal, stale); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("late takeover changed the replacement: %v", err)
	}
	if ok, err = box.Finish(ctx, *attempt, receipt); err != nil || !ok {
		t.Fatalf("duplicate delivery receipt changed the old send: %t %v", ok, err)
	}
	replace(runB, "blocked", "REVIEW_BLOCKED")
	rows, err = s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
	must(t, err)
	if len(rows) != 1 || !rows[0].Current || !ports.Equal(rows[0].RunID, &runB) || rows[0].ID == original.ID || rows[0].ClaimedAt != nil {
		t.Fatalf("replacement occurrence was suppressed or already claimed: %+v", rows)
	}
	must(t, s.SampleParentFollowThrough(ctx, p.Task.ID, time.Nanosecond))
	pending, err = box.Pending(ctx)
	must(t, err)
	if !slices.ContainsFunc(pending, func(n ports.Notification) bool { return n.Kind == ports.NoticeParentFollowUp }) {
		t.Fatalf("new review blocker did not produce a follow-up: %+v", pending)
	}
}

func TestActionableNoticeFollowThroughClusterDecisionExpires(t *testing.T) {
	for _, phase := range []string{"waiting_input", "blocked"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				s := noticeController(t)
				run := ports.RunID("run-00000000000000000000000000000001")
				q := ports.RequestID("request-00000000000000000000000000000001")
				p, caller := noticeParentWithQuestion(t, "cluster", phase, "codex", run, q)
				must(t, p.Nodes["verify"].Set("state_at", time.Now()))
				must(t, p.State.Set("nodes", p.Nodes))
				p.Notifications = nil
				p.CaptureParentNotifications(fixtureCodec{}, time.Now())
				seedDecisionParent(t, s, p)
				box := record.ParentOutbox{Store: s}
				kind := ports.NoticeParentInput
				if phase == "blocked" {
					kind = ports.NoticeParentBlocked
				}
				prompt := oneFollowThroughNotice(t, ctx, box, kind)
				claim, err := box.Claim(ctx, prompt)
				must(t, err)
				if claim == nil {
					t.Fatal("missing claim")
				}
				a, err := box.Begin(ctx, *claim, nil)
				must(t, err)
				if a == nil {
					t.Fatal("missing send intent")
				}
				finishFollowThroughNotice(t, ctx, box, *a)
				read := func() ports.NoticeFollowThrough {
					t.Helper()
					rows, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
					must(t, err)
					if len(rows) != 1 || rows[0].Delivery == nil || rows[0].Delivery.State != ports.NoticeSent {
						t.Fatalf("lost bound question delivery: %+v", rows)
					}
					return rows[0]
				}
				if f := read(); f.State != ports.FollowWaiting {
					t.Fatalf("fresh question: %+v", f)
				}
				time.Sleep(2 * ports.ActionObservationTTL)
				stale := read()
				if stale.State != ports.FollowPending || stale.Responsible != ports.ResponsibleNone {
					t.Fatalf("expiration transferred responsibility: %+v", stale)
				}
				_, err = s.AcknowledgeReceipt(ctx, caller.Principal, ports.ReceiptAckRequest{ParentID: p.Task.ID,
					FollowThrough: &ports.FollowThroughReceipt{Occurrence: stale.ID, Action: ports.FollowTakeover}})
				if !record.Is(err, ports.ErrStaleRequest) {
					t.Fatalf("stale decision was claimable: %v", err)
				}
				must(t, s.SampleParentFollowThrough(ctx, p.Task.ID, time.Nanosecond))
				rows, err := box.Pending(ctx)
				must(t, err)
				if len(rows) != 0 {
					t.Fatalf("stale observation queued a reminder: %+v", rows)
				}
				answered := record.Time(record.Now())
				member := p.Children[0]
				args, err := record.JSON(map[string]any{"node_id": member.Task.ChildName, "_generation": member.Generation,
					"_run_id": run, "_control_epoch": p.Epoch, "question_id": q})
				must(t, err)
				detail, err := record.JSON(map[string]any{"request_id": q, "state": "answered", "answered_at": record.Unix(answered)})
				must(t, err)
				result, err := record.JSON(map[string]any{"ok": true, "data": ports.ControlReceipt{
					Task: member.Task, RunID: &run, State: ports.EffectApplied,
					Detail: record.Document(detail),
				}})
				must(t, err)
				s.db.execFixture(t, ctx, `INSERT INTO workflow_commands(id,workflow_id,operation,principal,arguments,state,result)
					VALUES('fixture-answer',?,'answer',?,?,'acknowledged',?)`, p.Task.ID, caller.Principal, args, result)
				status, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
				must(t, err)
				if len(status) != 1 || status[0].Reason != "ANSWER_RECORDED" || status[0].Responsible != ports.ResponsibleController ||
					status[0].Delivery != nil || status[0].Since == nil || !status[0].Since.Equal(answered) {
					t.Fatalf("acknowledged answer reopened the old prompt or lost its handoff: %+v", status)
				}
			})
		})
	}
}

func oneFollowThroughNotice(t *testing.T, ctx context.Context, box ports.Outbox, kind ports.NoticeKind) ports.Notification {
	t.Helper()
	rows, err := box.Pending(ctx)
	must(t, err)
	var matches []ports.Notification
	for _, n := range rows {
		if n.Kind == kind {
			matches = append(matches, n)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("expected one %s notice, got %+v", kind, rows)
	}
	return matches[0]
}

func finishFollowThroughNotice(t *testing.T, ctx context.Context, box ports.Outbox, a ports.NoticeAttempt) {
	t.Helper()
	ok, err := box.Finish(ctx, a, ports.QueueReceipt{
		AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: observerReceipt,
	})
	if err != nil || !ok {
		t.Fatalf("finish: %t %v", ok, err)
	}
}

func TestActionableNoticeFollowThroughDelayedDelivery(t *testing.T) {
	for _, scope := range []string{"parent", "standalone"} {
		t.Run(scope, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				var box ports.Outbox
				var sample func(time.Duration) error
				var reopen func() ports.Outbox
				firstKind, followKind := ports.NoticeFailure, ports.NoticeFollowUp
				if scope == "parent" {
					f := newR2Fixture(t, false, nil)
					f.claim(t, r2Run)
					code := ports.ErrorCode("WORKER_FAILED")
					_, err := f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
						State: "blocked", Reason: &code})
					must(t, err)
					member := signalMemberOutbox(t, f, code)
					id := ports.TaskID("task-00000000000000000000000000000002")
					member.Parents.execFixture(t, ctx, "UPDATE workflows SET state_json=json_set(state_json,'$.nodes.verify.state_at',?) WHERE id=?",
						time.Now().UTC().Format(time.RFC3339Nano), id)
					must(t, member.SampleParentException(ctx, fixtureTask))
					initial := oneFollowThroughNotice(t, ctx, member, ports.NoticeParentBlocked)
					claim := observerClaim(t, member.Local, ctx, initial)
					attempt, err := member.Begin(ctx, claim, nil)
					must(t, err)
					if attempt == nil {
						t.Fatal("missing initial send")
					}
					box = record.ParentOutbox{Store: member.Parents}
					sample = func(d time.Duration) error { return member.Parents.SampleParentFollowThrough(ctx, id, d) }
					reopen = func() ports.Outbox {
						s, err := OpenParents(ctx, f.path, fixtureCodec{}, false)
						must(t, err)
						t.Cleanup(func() { s.Close() })
						return record.ParentOutbox{Store: s}
					}
					followKind = ports.NoticeParentFollowUp
					time.Sleep(time.Minute)
					must(t, sample(time.Minute))
					finishFollowThroughNotice(t, ctx, member, *attempt)
				} else {
					s, _, run, _, _ := fixtureReviewRun(t, `{}`)
					s.execFixture(t, ctx, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", fixtureSession, fixtureTask)
					row, err := s.Task(ctx, fixtureTask)
					must(t, err)
					code := ports.ErrorCode("WORKER_FAILED")
					n := &ports.Notification{TaskID: fixtureTask, Target: new(fixtureSession), Kind: firstKind,
						DedupeKey: "failure:" + string(fixtureTask) + ":" + string(run.Binding.RunID), Body: "fixture"}
					_, err = s.SettleRun(ctx, ports.RunOutcome{Run: run.Binding, ExpectedRevision: row.Revision,
						State: "blocked", Reason: &code, Notify: n})
					must(t, err)
					row, err = s.Task(ctx, fixtureTask)
					must(t, err)
					initial := oneFollowThroughNotice(t, ctx, s, firstKind)
					attempt := observerAttempt(t, s, ctx, observerClaim(t, s, ctx, initial))
					box = s
					sample = func(d time.Duration) error {
						return s.SampleNoticeFollowThrough(ctx, row, time.Now(), ports.NotificationPolicy{Mode: ports.NotificationNormal, StallInterval: d})
					}
					reopen = func() ports.Outbox { return observerReopen(t, s, ctx) }
					time.Sleep(time.Minute)
					must(t, sample(time.Minute))
					finishFollowThroughNotice(t, ctx, s, attempt)
				}
				n := oneFollowThroughNotice(t, ctx, box, followKind)
				begin := func(box ports.Outbox, interval time.Duration) *ports.NoticeAttempt {
					t.Helper()
					claim, err := box.Claim(ctx, oneFollowThroughNotice(t, ctx, box, followKind))
					must(t, err)
					if claim == nil || claim.Notice.ID != n.ID {
						t.Fatalf("lost reminder identity: %+v", claim)
					}
					claim.Mode, claim.StallInterval = ports.NotificationNormal, interval
					a, err := box.Begin(ctx, *claim, nil)
					must(t, err)
					return a
				}
				if a := begin(box, time.Minute); a != nil {
					t.Fatalf("late initial delivery did not move the deadline: %+v", a)
				}
				box = reopen()
				time.Sleep(time.Minute)
				if a := begin(box, 2*time.Minute); a != nil {
					t.Fatalf("longer policy did not move the deadline: %+v", a)
				}
				time.Sleep(time.Minute)
				for range 2 {
					must(t, sample(2*time.Minute))
				}
				a := begin(box, 2*time.Minute)
				if a == nil {
					t.Fatal("valid reminder was consumed before the deadline")
				}
				finishFollowThroughNotice(t, ctx, box, *a)
				finishFollowThroughNotice(t, ctx, box, *a)
				must(t, sample(2*time.Minute))
				rows, err := box.Pending(ctx)
				must(t, err)
				if len(rows) != 0 {
					t.Fatalf("settled reminder replayed: %+v", rows)
				}
			})
		})
	}
}

func TestActionableNoticeFollowThroughStallResampled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, ctx, run, _, _ := fixtureReviewRun(t, "{}")
		s.execFixture(t, ctx, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", fixtureSession, fixtureTask)
		row, err := s.Task(ctx, fixtureTask)
		must(t, err)
		policy := ports.NotificationPolicy{Mode: ports.NotificationNormal, StallInterval: 2 * time.Minute}
		sample := func(after time.Duration, ready bool) {
			t.Helper()
			time.Sleep(after)
			now := time.Now()
			detail := record.Document(`{"interval_seconds":60}`)
			var alerts []ports.WatchdogAlert
			if ready {
				detail = record.Document(`{"stall_ready":true,"interval_seconds":60}`)
				alerts = []ports.WatchdogAlert{{TaskID: fixtureTask, ID: "alert-stall", RunID: &run.Binding.RunID,
					Kind: ports.WatchdogStalled, State: "active", LastSeenAt: now, Detail: record.Document("{}")}}
			}
			must(t, s.SaveWatchdog(ctx, ports.WatchdogSample{Task: row.Summary.Task, Revision: row.Revision,
				Run: &run.Binding, At: now, Detail: detail, State: ports.ObservationWitnessed}, alerts))
			must(t, s.SampleNoticeFollowThrough(ctx, row, now, policy))
		}
		sample(2*time.Minute, true)
		sample(2*time.Minute, true)
		n := oneFollowThroughNotice(t, ctx, s, ports.NoticeFollowUp)
		policy.StallInterval = 10 * time.Minute
		begin := func() *ports.NoticeAttempt {
			t.Helper()
			c := observerClaim(t, s, ctx, oneFollowThroughNotice(t, ctx, s, ports.NoticeFollowUp))
			c.Mode, c.StallInterval = policy.Mode, policy.StallInterval
			a, err := s.Begin(ctx, c, nil)
			must(t, err)
			return a
		}
		// The observer retains the same active alert while the longer window fills.
		sample(time.Minute, false)
		if begin() != nil || observerHistory(t, s, ctx, n.ID).State != ports.NoticePending {
			t.Fatal("resampling consumed a pending reminder")
		}
		s = observerReopen(t, s, ctx)
		sample(5*time.Minute, true)
		if begin() != nil {
			t.Fatal("sent before the new deadline measured from first sighting")
		}
		time.Sleep(3 * time.Minute)
		if begin() != nil {
			t.Fatal("expired evidence authorized a send after the deadline")
		}
		sample(time.Minute, true)
		a := begin()
		if a == nil || a.Notice.ID != n.ID {
			t.Fatalf("lost the original reminder after fresh evidence: %+v", a)
		}
		finishFollowThroughNotice(t, ctx, s, *a)
		sample(time.Minute, true)
		if rows, err := s.Pending(ctx); err != nil || len(rows) != 0 {
			t.Fatalf("sent reminder replayed: %+v %v", rows, err)
		}
	})
}

func TestActionableNoticeFollowThroughHostLease(t *testing.T) {
	for _, scope := range []string{"standalone", "parent"} {
		t.Run(scope, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, offer, host, _, plan := hostCheckFixture(t)
				host.Identity.Node = offer.Identity.Node
				plan.Plan.Execute.Executor = host.Identity
				open := openHostCheckFixture(t, f, offer, plan)
				ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: open.Open.ID}
				id, owner := fixtureTask, ports.PrincipalID("@local")
				read := func() ([]ports.NoticeFollowThrough, error) {
					return f.ReadNoticeFollowThrough(f.ctx, f.current(t), &f.run.Binding.RunID)
				}
				ack := f.AcknowledgeNoticeFollowThrough
				if scope == "parent" {
					box := signalMemberOutbox(t, f, ports.ErrHostCheckHandoffPending)
					id, owner = "task-00000000000000000000000000000002", "fixture"
					read = func() ([]ports.NoticeFollowThrough, error) {
						return box.Parents.ReadParentFollowThrough(f.ctx, id, owner)
					}
					ack = box.Parents.AcknowledgeReceipt
				}
				current := func(state ports.FollowThroughState) ports.NoticeFollowThrough {
					t.Helper()
					rows, err := read()
					must(t, err)
					if len(rows) != 1 || rows[0].State != state {
						t.Fatalf("want %s: %+v", state, rows)
					}
					return rows[0]
				}
				initial := current(ports.FollowPending)
				lease, _, err := f.ClaimHostCheckHandoff(f.ctx, host, ref, ports.HostCheckClaim{
					Key: "fixture-claim", PlanSHA: open.PlanSHA, TTL: 10 * time.Second, Probe: hostProbe(ports.ObservationWitnessed)})
				must(t, err)
				for _, phase := range []string{"claimed", "running"} {
					if phase == "running" {
						must(t, f.RecordHostCheckProcess(f.ctx, host, ref, lease.Event.ID, ports.ProcessIdentity{PID: 11, Birth: "fixture"}, false))
					}
					if got := current(ports.FollowRecovering); got.Responsible != ports.ResponsibleExecutionHost || got.ProgressAt == nil || got.ID == initial.ID {
						t.Fatalf("%s lease left the controller responsible: %+v", phase, got)
					}
				}
				_, err = ack(f.ctx, owner, ports.ReceiptAckRequest{ParentID: id, Key: "stale-host-claim",
					FollowThrough: &ports.FollowThroughReceipt{Occurrence: initial.ID, Action: ports.FollowTakeover}})
				if !record.Is(err, ports.ErrStaleRequest) {
					t.Fatalf("old handoff was claimable: %v", err)
				}
				time.Sleep(time.Until(lease.ExpiresAt))
				if expired := current(ports.FollowPending); expired.ID == initial.ID || expired.Responsible != ports.ResponsibleController {
					t.Fatalf("expired lease did not return to reconciliation: %+v", expired)
				}
			})
		})
	}
}

func TestActionableNoticeFollowThroughLocalBudgetExpires(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	code := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
	_, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
		State: "blocked", Reason: &code, ReviewQuestion: "synthetic budget"})
	must(t, err)
	box := signalMemberOutbox(t, f, code)
	questions, err := f.Questions(f.ctx, new(fixtureTask), new("open"))
	must(t, err)
	if len(questions) != 1 {
		t.Fatalf("budget questions: %+v", questions)
	}
	pid := ports.TaskID("task-00000000000000000000000000000002")
	obs, err := record.JSON(ports.ActionObservation{RunID: &f.run.Binding.RunID, Generation: new(ports.Generation(0)),
		Questions: []ports.RequestID{questions[0].ID}, ReviewBudgetID: questions[0].ID, ObservedAt: new(time.Now().Add(-2 * ports.ActionObservationTTL))})
	must(t, err)
	box.Parents.execFixture(t, f.ctx, "UPDATE workflows SET state_json=json_set(state_json,'$.nodes.verify.action_items',json(?)) WHERE id=?", obs, pid)
	rows, err := box.Parents.ReadParentFollowThrough(f.ctx, pid, "fixture")
	must(t, err)
	if len(rows) != 1 || rows[0].State != ports.FollowWaiting || rows[0].Responsible != ports.ResponsibleHuman {
		t.Fatalf("expired observation erased open budget: %+v", rows)
	}
	_, err = box.Parents.AcknowledgeReceipt(f.ctx, "fixture", ports.ReceiptAckRequest{ParentID: pid,
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowTakeover, Occurrence: rows[0].ID}})
	if !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("outstanding budget could be taken over: %v", err)
	}
	must(t, box.Parents.SampleParentFollowThrough(f.ctx, pid, time.Nanosecond))
	pending, err := box.Parents.PendingParentNotices(f.ctx)
	must(t, err)
	if slices.ContainsFunc(pending, func(n ports.Notification) bool { return n.Kind == ports.NoticeParentFollowUp }) {
		t.Fatalf("budget incorrectly escalated to controller: %+v", pending)
	}
	runs, err := f.Runs(f.ctx, fixtureTask)
	must(t, err)
	if len(runs) != 1 {
		t.Fatalf("sampling changed the review run: %+v", runs)
	}
}

func TestActionableNoticeFollowThroughParentResumeLaunchExhausted(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	code := ports.ErrorCode("MUTATION_VIOLATION")
	member := signalMemberOutbox(t, f, code)
	f.claim(t, r2Run)
	ctx := f.ctx
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		_, err := f.event(ctx, tx, fixtureTask, &f.run.Binding.RunID, "worker_dispatch_open", map[string]int{"attempt": 1})
		return err
	}))
	_, err := f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
		State: "blocked", Reason: &code})
	must(t, err)
	parent := member.Parents
	box := record.ParentOutbox{Store: parent}
	id := ports.TaskID("task-00000000000000000000000000000002")
	read := func() []ports.NoticeFollowThrough {
		t.Helper()
		rows, err := parent.ReadParentFollowThrough(ctx, id, "fixture")
		must(t, err)
		return rows
	}
	ack := func(occurrence string) error {
		_, err := parent.AcknowledgeReceipt(ctx, "fixture", ports.ReceiptAckRequest{ParentID: id,
			FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowTakeover, Occurrence: occurrence}})
		return err
	}
	must(t, member.SampleParentException(ctx, fixtureTask))
	initial := oneFollowThroughNotice(t, ctx, member, ports.NoticeParentBlocked)
	claim := observerClaim(t, member.Local, ctx, initial)
	attempt, err := member.Begin(ctx, claim, nil)
	must(t, err)
	if attempt == nil {
		t.Fatal("missing member notice send intent")
	}
	finishFollowThroughNotice(t, ctx, member, *attempt)
	rows := read()
	if len(rows) != 1 || rows[0].Reason != code || rows[0].Delivery == nil || rows[0].Delivery.State != ports.NoticeSent {
		t.Fatalf("missing original member incident: %+v", rows)
	}
	old := rows[0]
	must(t, ack(old.ID))
	must(t, parent.SampleParentFollowThrough(ctx, id, time.Nanosecond))
	oldReminder, err := box.Claim(ctx, oneFollowThroughNotice(t, ctx, box, ports.NoticeParentFollowUp))
	must(t, err)
	if oldReminder == nil {
		t.Fatal("missing original reminder claim")
	}

	// Reconciliation changes the current task reason while retaining the run outcome.
	evidence, err := f.RecoveryEvidence(ctx, fixtureTask, r2Run)
	must(t, err)
	recovery, err := record.Decode[recoveryView](string(evidence))
	must(t, err)
	_, err = f.RecordRecovery(ctx, ports.RecoveryResolution{Run: f.run.Binding, Actor: "fixture", Token: recovery.Token,
		Evidence: record.Digest([]byte("synthetic reconciliation"))})
	must(t, err)
	if rows := read(); len(rows) != 1 || rows[0].ID != old.ID || rows[0].Current || rows[0].State != ports.FollowSuperseded {
		t.Fatalf("reconciliation left the original incident current: %+v", rows)
	}
	if err := ack(old.ID); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("original incident still accepts acknowledgment: %v", err)
	}
	if a, err := box.Begin(ctx, *oldReminder, nil); err != nil || a != nil {
		t.Fatalf("original reminder crossed the send fence: %+v %v", a, err)
	}
	must(t, member.SampleParentException(ctx, fixtureTask))
	if queued, err := member.Pending(ctx); err != nil || len(queued) != 0 {
		t.Fatalf("reconciliation reopened the original member notice: %+v %v", queued, err)
	}

	// The scheduler exhausts dispatch without recording a new execution run.
	must(t, parent.write(ctx, func(tx *sql.Tx) error {
		p, err := parent.parent(ctx, tx, id)
		if err != nil {
			return err
		}
		node := p.Nodes["verify"]
		must(t, node.Set("error", ports.ErrLaunchFailed))
		must(t, node.Set("resume_from", r2Run))
		must(t, node.Set("launch_attempts", 3))
		must(t, node.Set("state_at", time.Now().Add(-time.Minute)))
		must(t, p.State.Set("nodes", p.Nodes))
		return parent.saveParent(ctx, tx, p)
	}))
	rows = read()
	if len(rows) != 2 || !rows[0].Current || rows[0].ID == old.ID || rows[0].TaskID != fixtureTask ||
		!record.Equal(rows[0].ParentID, &id) || !record.Equal(rows[0].RunID, new(r2Run)) ||
		!record.Equal(rows[0].Generation, old.Generation) || !record.Equal(rows[0].Epoch, old.Epoch) ||
		rows[0].Reason != ports.ErrLaunchFailed || rows[0].State != ports.FollowPending || rows[0].Responsible != ports.ResponsibleController ||
		rows[0].ClaimedAt != nil || rows[0].Resolution != nil || rows[1].ID != old.ID || rows[1].State != ports.FollowSuperseded {
		t.Fatalf("missing distinct parent launch incident: %+v", rows)
	}
	current := rows[0]
	if current.Recovery == nil || current.Recovery.State != "exhausted" || current.Recovery.Failures != 3 || current.Recovery.Remaining != 0 ||
		current.Delivery != nil {
		t.Fatalf("launch exhaustion did not report its own recovery and delivery: %+v", current)
	}
	for range 2 {
		must(t, member.SampleParentException(ctx, fixtureTask))
	}
	launchNotice := oneFollowThroughNotice(t, ctx, member, ports.NoticeParentBlocked)
	if launchNotice.ID == initial.ID {
		t.Fatalf("launch failure reused the original notice: %+v", launchNotice)
	}
	launchClaim := observerClaim(t, member.Local, ctx, launchNotice)
	launchAttempt, err := member.Begin(ctx, launchClaim, nil)
	must(t, err)
	if launchAttempt == nil {
		t.Fatal("parent launch failure did not reach send intent")
	}
	finishFollowThroughNotice(t, ctx, member, *attempt)
	if next := read()[0]; next.ID != current.ID || next.Delivery == nil || next.Delivery.State != ports.NoticeUnknown {
		t.Fatalf("old receipt changed the parent launch notice: %+v", next)
	}
	finishFollowThroughNotice(t, ctx, member, *launchAttempt)
	if next := read()[0]; next.ID != current.ID || next.Delivery == nil || next.Delivery.State != ports.NoticeSent || next.ClaimedAt != nil {
		t.Fatalf("parent launch delivery was not independent of handling: %+v", next)
	}
	must(t, ack(current.ID))
	must(t, parent.SampleParentFollowThrough(ctx, id, time.Nanosecond))
	if reminder := oneFollowThroughNotice(t, ctx, box, ports.NoticeParentFollowUp); reminder.ID == oldReminder.Notice.ID {
		t.Fatalf("launch failure reused the original reminder: %+v", reminder)
	}
	runs, err := f.Runs(ctx, fixtureTask)
	must(t, err)
	if len(runs) != 1 || runs[0].Binding.RunID != r2Run || !record.Equal(runs[0].Reason, &code) {
		t.Fatalf("notification handling changed the execution ledger: %+v", runs)
	}
}

func TestActionableNoticeFollowThroughConflictRepair(t *testing.T) {
	t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", "task-00000000000000000000000000000002")
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	authority := signalMemberOutbox(t, f, "WORKER_FAILED").Parents
	id := ports.TaskID("task-00000000000000000000000000000002")
	save := func(state string, reason ports.ErrorCode) {
		t.Helper()
		must(t, authority.write(f.ctx, func(tx *sql.Tx) error {
			p, err := authority.parent(f.ctx, tx, id)
			if err != nil {
				return err
			}
			node := p.Nodes["verify"]
			must(t, node.Set("state", "integration_conflict"))
			must(t, node.Set("state_at", time.Now().Add(-time.Hour).Truncate(time.Minute)))
			delete(node, "run_id")
			node["manifest"] = []byte(`{"conflict":{"previous_head":"fixture-head","commit":"fixture-incoming"},"dependencies":[]}`)
			member, err := p.Child("verify")
			must(t, err)
			p.Children[0] = member
			must(t, p.Prepare(fixtureCodec{}))
			member = p.Children[0]
			key := record.ConflictKey(id, member)
			must(t, node.Set("conflict_repairs", map[string]record.ConflictRepair{key: {
				Key: key, State: state, Reason: reason, Epoch: p.Epoch, Owner: p.Task.Owner, Spec: p.SpecDigest,
				Manifest: member.Manifest.Digest, Authorization: record.Digest([]byte("fixture authorization")), SelectionVersion: 1,
			}}))
			must(t, p.State.Set("nodes", p.Nodes))
			return saveParentOutbox(f.ctx, tx, &p)
		}))
	}
	read := func(state ports.FollowThroughState, role ports.ExecutionResponsible) ports.NoticeFollowThrough {
		t.Helper()
		rows, err := authority.ReadParentFollowThrough(f.ctx, id, "fixture")
		must(t, err)
		if len(rows) != 1 || rows[0].TaskID != fixtureTask || rows[0].State != state || rows[0].Responsible != role {
			t.Fatalf("want %s/%s: %+v", state, role, rows)
		}
		return rows[0]
	}
	save("failed", "REPAIR_CHECKS_FAILED")
	failed := read(ports.FollowPending, ports.ResponsibleController)
	must(t, authority.SampleParentFollowThrough(f.ctx, id, time.Nanosecond))
	box := record.ParentOutbox{Store: authority}
	claim, err := box.Claim(f.ctx, oneFollowThroughNotice(t, f.ctx, box, ports.NoticeParentFollowUp))
	must(t, err)
	if claim == nil {
		t.Fatal("terminal repair missing actionable reminder")
	}
	save("running", "")
	read(ports.FollowRecovering, ports.ResponsibleWorker)
	if a, err := box.Begin(f.ctx, *claim, nil); err != nil || a != nil {
		t.Fatalf("obsolete terminal reminder crossed Begin: %+v %v", a, err)
	}
	save("running", record.RepairCleanupUnknown)
	if got := read(ports.FollowPending, ports.ResponsibleController); got.Reason != record.RepairCleanupUnknown {
		t.Fatalf("unverified cleanup hidden by running state: %+v", got)
	}
	save("ready", "")
	read(ports.FollowRecovering, ports.ResponsibleParentScheduler)
	save("unavailable", "REPAIR_NOT_AUTHORIZED")
	read(ports.FollowRecovering, ports.ResponsibleParentScheduler)
	must(t, authority.SampleParentFollowThrough(f.ctx, id, time.Nanosecond))
	if pending, err := box.Pending(f.ctx); err != nil || len(pending) != 0 {
		t.Fatalf("repair in progress queued a controller reminder: %+v %v", pending, err)
	}
	save("failed", "REPAIR_CHECKS_REQUIRED")
	if next := read(ports.FollowPending, ports.ResponsibleController); next.ID == failed.ID {
		t.Fatalf("new terminal repair retained the previous occurrence: %+v", next)
	}
}

func TestActionableNoticeFollowThroughFailureMuteAndRetryStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, ctx, run, _, _ := fixtureReviewRun(t, `{}`)
		s.execFixture(t, ctx, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", fixtureSession, fixtureTask)
		const policyInterval = 10 * time.Second
		policy := ports.NotificationPolicy{Mode: ports.NotificationNormal, StallInterval: policyInterval}
		read := func(store *Local) (ports.TaskRecord, ports.NoticeFollowThrough) {
			t.Helper()
			row, active, err := store.WatchdogTarget(ctx, fixtureTask)
			must(t, err)
			rows, err := store.ReadNoticeFollowThrough(ctx, row, &active.Binding.RunID)
			must(t, err)
			for _, f := range rows {
				if f.Current {
					return row, f
				}
			}
			t.Fatalf("missing current handling: %+v", rows)
			return row, ports.NoticeFollowThrough{}
		}
		must(t, s.SaveProgress(ctx, ports.RunProgress{Run: run.Binding, Stage: record.Document(
			`{"turn":1,"stage_id":"implement","transport_recovery":{"state":"retrying","failures":1,"limit":2,"dispatch_event_id":7}}`)}))
		row, retry := read(s)
		if retry.State != ports.FollowRecovering {
			t.Fatalf("missing retry receipt: %+v", retry)
		}
		must(t, s.SetTaskFailureMuted(ctx, fixtureTask, true))
		watchdog := func(store *Local, state string) {
			t.Helper()
			now := time.Now()
			must(t, store.SaveWatchdog(ctx, ports.WatchdogSample{Task: row.Summary.Task, Revision: row.Revision, Run: &run.Binding,
				At: now, Detail: record.Document(`{"stall_ready":true,"interval_seconds":60}`), State: ports.ObservationWitnessed},
				[]ports.WatchdogAlert{{TaskID: fixtureTask, ID: "alert-fixture", RunID: &run.Binding.RunID, Kind: ports.WatchdogStalled,
					State: state, LastSeenAt: now, Detail: record.Document(`{}`)}}))
		}
		watchdog(s, "active")
		time.Sleep(policyInterval)
		peer := observerReopen(t, s, ctx)
		watchdog(peer, "active")
		_, stall := read(peer)
		if stall.Reason != ports.WatchdogStalled || stall.State != ports.FollowPending || stall.Recovery == nil {
			t.Fatalf("current stall obscured by retry: %+v", stall)
		}
		must(t, peer.SampleNoticeFollowThrough(ctx, row, time.Now(), policy))
		n := oneFollowThroughNotice(t, ctx, peer, ports.NoticeFollowUp)
		claim := observerClaim(t, peer, ctx, n)
		claim.Mode, claim.StallInterval = policy.Mode, policyInterval
		finishFollowThroughNotice(t, ctx, peer, observerAttempt(t, peer, ctx, claim))
		time.Sleep(time.Second)
		watchdog(peer, "resolved")
		if _, got := read(peer); got.ID != retry.ID || got.State != ports.FollowRecovering {
			t.Fatalf("resolved stall still owned the current occurrence: %+v", got)
		}
		code := ports.ErrorCode("WORKER_FAILED")
		_, err := peer.SettleRun(ctx, ports.RunOutcome{Run: run.Binding, ExpectedRevision: row.Revision,
			State: "blocked", Reason: &code})
		must(t, err)
		must(t, peer.SetTaskFailureMuted(ctx, fixtureTask, false))
		row, blocked := read(peer)
		time.Sleep(policyInterval)
		must(t, peer.SampleNoticeFollowThrough(ctx, row, time.Now(), policy))
		claimed := oneFollowThroughNotice(t, ctx, peer, ports.NoticeFollowUp)
		old := observerClaim(t, peer, ctx, claimed)
		_, err = peer.AcknowledgeNoticeFollowThrough(ctx, "@local", ports.ReceiptAckRequest{ParentID: fixtureTask,
			FollowThrough: &ports.FollowThroughReceipt{Occurrence: blocked.ID, Action: ports.FollowTakeover}})
		must(t, err)
		time.Sleep(policyInterval)
		must(t, peer.SampleNoticeFollowThrough(ctx, row, time.Now(), policy))
		pending := oneFollowThroughNotice(t, ctx, peer, ports.NoticeFollowUp)
		must(t, peer.SetTaskFailureMuted(ctx, fixtureTask, true))
		must(t, peer.SetTaskFailureMuted(ctx, fixtureTask, false))
		if a, err := peer.Begin(ctx, old, nil); err != nil || a != nil {
			t.Fatalf("pre-mute claim reached intent: %+v %v", a, err)
		}
		for _, id := range []ports.NoticeID{claimed.ID, pending.ID} {
			if got := observerHistory(t, peer, ctx, id); got.State != ports.NoticeMuted || got.Reason == nil || *got.Reason != ports.TaskFailureMuted {
				t.Fatalf("unsent failure was not permanently muted: %+v", got)
			}
		}
		if got := observerHistory(t, peer, ctx, n.ID); got.State != ports.NoticeSent {
			t.Fatalf("mute rewrote sent stall: %+v", got)
		}
	})
}
