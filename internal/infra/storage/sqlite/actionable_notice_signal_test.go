package sqlite

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestActionableNoticeSignalProgressBegin(t *testing.T) {
	for _, tc := range []struct {
		name, next                              string
		resample, replace, expire, legacy, send bool
	}{
		{name: "review", next: "review"},
		{name: "verify", next: "verify", send: true},
		{name: "review-resampled", next: "review", resample: true},
		{name: "verify-resampled", next: "verify", resample: true, send: true},
		{name: "verify-replaced", next: "verify", resample: true, replace: true},
		{name: "verify-expired", next: "verify", expire: true},
		{name: "verify-legacy", next: "verify", legacy: true, send: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, ctx, run, _, _ := fixtureReviewRun(t, `{}`)
				s.execFixture(t, ctx, "UPDATE tasks SET origin_kind='codex', origin_session_id=? WHERE id=?", fixtureSession, fixtureTask)
				stage := func(id string) {
					t.Helper()
					must(t, s.SaveProgress(ctx, ports.RunProgress{Run: run.Binding, Stage: record.Document(`{"turn":1,"stage_id":"` + id + `"}`)}))
				}
				stage("verify")
				observation := notice.ProgressObservation{Stage: "verify", Attempt: 1, Owner: ports.ProcessLive,
					Checks: &ports.CheckProgress{LastSettled: &ports.CheckExecution{
						Task: fixtureTask, Run: run.Binding.RunID, Attempt: 1, Product: new(ports.ProductID("fixture-product")),
						Result: &ports.CheckExecutionResult{Event: 7, Passed: true},
					}}}
				sample := func() {
					t.Helper()
					row, active, err := s.WatchdogTarget(ctx, fixtureTask)
					must(t, err)
					raw, err := record.JSON(observation)
					must(t, err)
					must(t, s.SaveWatchdog(ctx, ports.WatchdogSample{Task: row.Summary.Task, Revision: row.Revision, Run: &active.Binding,
						At: time.Now(), Detail: record.Document(raw), State: ports.ObservationWitnessed}, nil))
				}
				sample()
				now := time.Now()
				key := ports.ProgressKey(string(run.Binding.RunID), now.Add(-time.Minute), now, time.Minute)
				body, checkpoint, legacy := observation.Milestone(fixtureTask, run.Binding.RunID, !tc.legacy)
				if tc.legacy {
					checkpoint = legacy
				}
				n, err := s.EnqueueNotice(ctx, ports.Notification{TaskID: fixtureTask, Kind: ports.NoticeProgress, Body: body,
					Target: new(fixtureSession), DedupeKey: key + ":" + string(checkpoint)})
				must(t, err)
				restarted := observerReopen(t, s, ctx)
				claim := observerClaim(t, restarted, ctx, n)
				if !tc.legacy {
					claim.ProgressModeSource = ports.NotificationLegacyDefault
				}
				if tc.next != observation.Stage {
					stage(tc.next)
				}
				if tc.resample {
					observation.Stage = tc.next
					if tc.replace {
						observation.Checks.LastSettled.Product = new(ports.ProductID("replacement-product"))
					}
					time.Sleep(time.Millisecond)
					sample()
				}
				if tc.expire {
					time.Sleep(time.Minute)
				}
				attempt, err := restarted.Begin(ctx, claim, nil)
				must(t, err)
				if tc.send {
					if attempt == nil {
						t.Fatal("current verification never reached intent")
					}
					return
				}
				if attempt != nil || observerHistory(t, s, ctx, n.ID).State != ports.NoticeCancelled {
					t.Fatalf("old verification crossed Begin: %+v", attempt)
				}
				if !tc.resample {
					return
				}
				key = ports.ProgressKey(string(run.Binding.RunID), now.Add(-2*time.Minute), now, 2*time.Minute)
				body, checkpoint, _ = observation.Milestone(fixtureTask, run.Binding.RunID, true)
				current, err := s.EnqueueNotice(ctx, ports.Notification{TaskID: fixtureTask, Kind: ports.NoticeProgress, Body: body,
					Target: new(fixtureSession), DedupeKey: key + ":" + string(checkpoint)})
				must(t, err)
				claim = observerClaim(t, restarted, ctx, current)
				claim.ProgressModeSource = ports.NotificationLegacyDefault
				if a, err := restarted.Begin(ctx, claim, nil); err != nil || a == nil || a.Notice.ID == n.ID {
					t.Fatalf("replacement checkpoint lost: %+v, %v", a, err)
				}
			})
		})
	}
}

// Use the execution database and a separate parent ledger, as the local
// observer does. The fixture has no worktree manifest and uses generation 0.
func signalMemberOutbox(t *testing.T, f r2Fixture, code ports.ErrorCode) LocalOutbox {
	t.Helper()
	ctx := f.ctx
	must(t, InitializeParents(ctx, f.path))
	s, err := OpenParents(ctx, f.path, fixtureCodec{}, false)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	p, _ := noticeParentWithQuestion(t, "local", "blocked", "dsh", f.run.Binding.RunID, "fixture-question")
	must(t, p.State.Set("origin", []string{"codex", fixtureSession}))
	p.Notifications = nil
	node := p.Nodes["verify"]
	must(t, node.Set("error", code))
	must(t, node.Set("run_error", code))
	delete(node, "action_items")
	delete(node, "notice_evidence")
	must(t, p.State.Set("nodes", p.Nodes))
	doc, err := p.EncodeState()
	must(t, err)
	s.execFixture(t, ctx, `INSERT INTO workflows(id,owner,request_key,request_digest,spec_json,spec_digest,state_json,status,created_at,updated_at)
		VALUES(?,?,'notice','digest',?,?,?,'running',?,?)`, p.Task.ID, p.Task.Owner, string(p.SpecDoc), p.SpecDigest, doc, record.Now(), record.Now())
	s.execFixture(t, ctx, "INSERT INTO workflow_tasks(task_id,workflow_id) VALUES(?,?)", fixtureTask, p.Task.ID)
	f.execFixture(t, ctx, "UPDATE tasks SET origin_kind='child_task',repo_root=?,repo_key=? WHERE id=?",
		p.Task.Repository.Root, p.Task.Repository.Key, fixtureTask)
	return LocalOutbox{Local: f.Local, Parents: s}
}

func sampleMemberNotices(t *testing.T, box LocalOutbox, want int) []ports.Notification {
	t.Helper()
	must(t, box.SampleParentException(t.Context(), fixtureTask))
	history, err := box.NoticeHistory(t.Context(), fixtureTask)
	must(t, err)
	var out []ports.Notification
	for _, n := range history {
		if n.Kind == ports.NoticeParentBlocked {
			out = append(out, n)
		}
	}
	if len(out) != want {
		t.Fatalf("want %d member notices, got %+v", want, out)
	}
	return out
}

func TestActionableNoticeSignalParentBudget(t *testing.T) {
	for _, state := range []ports.NoticeState{ports.NoticeSent, ports.NoticeUnknown, ports.NoticeClaimed, ports.NoticePending} {
		t.Run(string(state), func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			f.claim(t, r2Run)
			checks, product := f.openChecks(t)
			must(t, f.SaveChecks(f.ctx, checks))
			code := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
			_, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
				State: "blocked", Reason: &code, ReviewQuestion: "synthetic budget", Product: &product,
				Stage: record.Document(`{"state":"blocked","notice_evidence":{"reason":"REVIEW_CHANGES_REQUESTED","review_budget":true}}`)})
			must(t, err)
			box := signalMemberOutbox(t, f, code)
			rows, err := f.Questions(f.ctx, new(fixtureTask), new("open"))
			must(t, err)
			if len(rows) != 1 || rows[0].Kind != ports.ReviewBudgetQuestion {
				t.Fatalf("missing local budget: %+v", rows)
			}
			answer := func() {
				t.Helper()
				_, err := f.RecordAnswer(f.ctx, fixtureTask, ports.AnswerRequest{QuestionID: rows[0].ID, Answer: "+2"})
				must(t, err)
			}
			if state == ports.NoticePending {
				answer()
				sampleMemberNotices(t, box, 0)
				return
			}
			first := sampleMemberNotices(t, box, 1)[0]
			if !strings.Contains(first.Body, "追加审阅轮次") {
				t.Fatalf("missing decision: %s", first.Body)
			}
			claim := observerClaim(t, f.Local, f.ctx, first)
			var a *ports.NoticeAttempt
			var receipt ports.QueueReceipt
			finish := func() {
				t.Helper()
				ok, err := box.Finish(f.ctx, *a, receipt)
				if err != nil || !ok {
					t.Fatalf("matching budget receipt lost: %t, %v", ok, err)
				}
			}
			if state == ports.NoticeSent || state == ports.NoticeUnknown {
				a, err = box.Begin(f.ctx, claim, nil)
				must(t, err)
				if a == nil {
					t.Fatal("open budget lost its send intent")
				}
				receipt = ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: fixtureSession, MessageID: observerReceipt}
				if state == ports.NoticeSent {
					finish()
				}
			}
			answer()
			if state == ports.NoticeClaimed {
				if attempt, err := box.Begin(f.ctx, claim, nil); err != nil || attempt != nil {
					t.Fatalf("answered budget reached send intent: %+v %v", attempt, err)
				}
				state = ports.NoticeCancelled
			}
			box.Local = observerReopen(t, f.Local, f.ctx)
			for range 2 {
				history := sampleMemberNotices(t, box, 1)
				if history[0].ID != first.ID || history[0].State != state {
					t.Fatalf("reply reopened a blocked member: %+v", history)
				}
			}
			if state == ports.NoticeUnknown {
				finish()
			}
			if state == ports.NoticeSent {
				// Explicit resume creates a new, independently answerable question.
				row := f.current(t)
				_, err = f.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, Kind: ports.RunResume,
					ExpectedRowRevision: row.Revision, Frozen: row.Spec, RunID: r2Next})
				must(t, err)
				f.claim(t, r2Next)
				_, err = f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
					State: "blocked", Reason: &code, ReviewQuestion: "next budget",
					Stage: record.Document(`{"state":"blocked","notice_evidence":{"reason":"REVIEW_CHANGES_REQUESTED","review_budget":true}}`)})
				must(t, err)
				box.Parents.execFixture(t, f.ctx, `UPDATE workflows SET state_json=json_set(state_json,'$.nodes.verify.run_id',?)`, r2Next)
				next := sampleMemberNotices(t, box, 2)[1]
				if a, err := box.Begin(f.ctx, observerClaim(t, box.Local, f.ctx, next), nil); err != nil || a == nil || a.Notice.ID == first.ID {
					t.Fatalf("new budget did not reach intent: %+v %v", a, err)
				}
			}
		})
	}
}

func TestActionableNoticeSignalReviewWithoutBudget(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	code := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
	_, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision, State: "blocked", Reason: &code})
	must(t, err)
	box := signalMemberOutbox(t, f, code)
	first := sampleMemberNotices(t, box, 1)[0]
	claim := observerClaim(t, f.Local, f.ctx, first)
	if a, err := box.Begin(f.ctx, claim, nil); err != nil || a == nil || !strings.Contains(a.Notice.Body, "待核实") {
		t.Fatalf("review without a budget decision was suppressed: %+v %v", a, err)
	}
}

func TestActionableNoticeSignalParentHostLease(t *testing.T) {
	for _, stale := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f, offer, host, _, plan := hostCheckFixture(t)
			host.Identity.Node = offer.Identity.Node
			plan.Plan.Execute.Executor = host.Identity
			open := openHostCheckFixture(t, f, offer, plan)
			ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: open.Open.ID}
			box := signalMemberOutbox(t, f, ports.ErrHostCheckHandoffPending)
			first := sampleMemberNotices(t, box, 1)[0]
			claim := observerClaim(t, f.Local, f.ctx, first)
			if !stale {
				if a, err := box.Begin(f.ctx, claim, nil); err != nil || a == nil {
					t.Fatalf("pending handoff intent: %+v, %v", a, err)
				}
			}
			lease, _, err := f.ClaimHostCheckHandoff(f.ctx, host, ref, ports.HostCheckClaim{
				Key: "claim", PlanSHA: open.PlanSHA, TTL: 10 * time.Second, Probe: hostProbe(ports.ObservationWitnessed)})
			must(t, err)
			if !stale {
				n := sampleMemberNotices(t, box, 2)[1]
				c := observerClaim(t, f.Local, f.ctx, n)
				must(t, f.RecordHostCheckProcess(f.ctx, host, ref, lease.Event.ID, ports.ProcessIdentity{PID: 11, Birth: "fixture"}, false))
				sampleMemberNotices(t, box, 2)
				if a, err := box.Begin(f.ctx, c, nil); err != nil || a == nil {
					t.Fatalf("process record displaced current lease: %+v, %v", a, err)
				}
			}
			time.Sleep(time.Until(lease.ExpiresAt))
			want := 3
			if stale {
				want = 2
				if a, err := box.Begin(f.ctx, claim, nil); err != nil || a != nil || observerHistory(t, f.Local, f.ctx, first.ID).State != ports.NoticeCancelled {
					t.Fatalf("initial wait crossed expired lease: %+v, %v", a, err)
				}
			}
			rows := sampleMemberNotices(t, box, want)
			current := rows[want-1]
			if !strings.Contains(current.Body, "Reconcile the expired execution") || strings.Contains(current.Body, "Have the authorized checker return") {
				t.Fatalf("wrong reconciliation instructions: %q", current.Body)
			}
			c := observerClaim(t, f.Local, f.ctx, current)
			if a, err := box.Begin(f.ctx, c, nil); err != nil || a == nil || a.Notice.ID == first.ID {
				t.Fatalf("missing distinct expired lease intent: %+v, %v", a, err)
			}
			sampleMemberNotices(t, box, want)
		})
	}
}

func legacyMemberNotice(t *testing.T, f r2Fixture, n ports.Notification) ports.Notification {
	t.Helper()
	prefix, _, ok := strings.Cut(n.DedupeKey, ":signal:")
	if !ok {
		t.Fatalf("missing signal key: %s", n.DedupeKey)
	}
	n.DedupeKey = fmt.Sprintf("%s:%d", prefix, f.current(t).Revision)
	f.execFixture(t, f.ctx, "UPDATE notifications SET dedupe_key=? WHERE id=?", n.DedupeKey, n.ID)
	return n
}

func TestActionableNoticeSignalParentLegacyHostLease(t *testing.T) {
	for _, state := range []ports.NoticeState{ports.NoticeSent, ports.NoticeUnknown, ports.NoticeClaimed} {
		t.Run(string(state), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, offer, host, _, plan := hostCheckFixture(t)
				host.Identity.Node = offer.Identity.Node
				plan.Plan.Execute.Executor = host.Identity
				open := openHostCheckFixture(t, f, offer, plan)
				ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: open.Open.ID}
				box := signalMemberOutbox(t, f, ports.ErrHostCheckHandoffPending)
				first := legacyMemberNotice(t, f, sampleMemberNotices(t, box, 1)[0])
				revision := f.current(t).Revision
				claim := observerClaim(t, f.Local, f.ctx, first)
				var prior *ports.NoticeAttempt
				finish := func() {
					t.Helper()
					ok, err := box.Finish(f.ctx, *prior, ports.QueueReceipt{
						AttemptID: prior.AttemptID, Binding: prior.Binding, Target: fixtureSession, MessageID: observerReceipt,
					})
					if err != nil || !ok {
						t.Fatalf("legacy receipt: %t, %v", ok, err)
					}
				}
				if state != ports.NoticeClaimed {
					var err error
					prior, err = box.Begin(f.ctx, claim, nil)
					must(t, err)
					if prior == nil {
						t.Fatal("current legacy guidance lost its send intent")
					}
				}
				if state == ports.NoticeSent {
					finish()
				}
				sampleMemberNotices(t, box, 1)
				time.Sleep(time.Second)
				lease, _, err := f.ClaimHostCheckHandoff(f.ctx, host, ref, ports.HostCheckClaim{
					Key: "claim", PlanSHA: open.PlanSHA, TTL: 10 * time.Second, Probe: hostProbe(ports.ObservationWitnessed)})
				must(t, err)
				if f.current(t).Revision != revision {
					t.Fatal("fixture must keep the task revision across handoff changes")
				}
				box.Local = observerReopen(t, f.Local, f.ctx)
				time.Sleep(time.Until(lease.ExpiresAt))
				wantPrior := state
				if state == ports.NoticeClaimed {
					a, err := box.Begin(f.ctx, claim, nil)
					must(t, err)
					if a != nil {
						t.Fatalf("obsolete legacy handoff reached send intent: %+v", a)
					}
					wantPrior = ports.NoticeCancelled
				}
				current := sampleMemberNotices(t, box, 2)[1]
				a, err := box.Begin(f.ctx, observerClaim(t, box.Local, f.ctx, current), nil)
				must(t, err)
				if a == nil || a.Notice.ID == first.ID || !strings.Contains(a.Notice.Body, "Reconcile the expired execution") ||
					strings.Contains(a.Notice.Body, "Have the authorized checker return") {
					t.Fatalf("missing current reconciliation intent: %+v", a)
				}
				sampleMemberNotices(t, box, 2)
				if got := observerHistory(t, box.Local, f.ctx, first.ID); got.State != wantPrior {
					t.Fatalf("legacy history state %s, want %s", got.State, wantPrior)
				}
				if state == ports.NoticeUnknown {
					finish()
					sampleMemberNotices(t, box, 2)
				}
			})
		})
	}
}

func TestActionableNoticeSignalParentCurrentLegacyHostLease(t *testing.T) {
	for _, expired := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f, offer, host, _, plan := hostCheckFixture(t)
			host.Identity.Node = offer.Identity.Node
			plan.Plan.Execute.Executor = host.Identity
			open := openHostCheckFixture(t, f, offer, plan)
			ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: open.Open.ID}
			lease, _, err := f.ClaimHostCheckHandoff(f.ctx, host, ref, ports.HostCheckClaim{
				Key: "claim", PlanSHA: open.PlanSHA, TTL: 10 * time.Second, Probe: hostProbe(ports.ObservationWitnessed)})
			must(t, err)
			want := "Wait for the checker holding the lease"
			if expired {
				time.Sleep(time.Until(lease.ExpiresAt))
				want = "Reconcile the expired execution"
			}
			box := signalMemberOutbox(t, f, ports.ErrHostCheckHandoffPending)
			current := legacyMemberNotice(t, f, sampleMemberNotices(t, box, 1)[0])
			claim := observerClaim(t, f.Local, f.ctx, current)
			if !expired {
				must(t, f.RecordHostCheckProcess(f.ctx, host, ref, lease.Event.ID, ports.ProcessIdentity{PID: 11, Birth: "fixture"}, false))
			}
			sampleMemberNotices(t, box, 1)
			a, err := box.Begin(f.ctx, claim, nil)
			must(t, err)
			if a == nil || !strings.Contains(a.Notice.Body, want) {
				t.Fatalf("legacy guidance for the current handoff lost its send intent: %+v", a)
			}
			sampleMemberNotices(t, box, 1)
		})
	}
}
