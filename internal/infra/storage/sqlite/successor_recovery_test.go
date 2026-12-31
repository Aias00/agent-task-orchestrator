package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

// The outbox fixture writes native events manually to control transaction
// boundaries. Construct the same pinned read set as PrepareRun before delivery.
func pinFixtureAdmission(t *testing.T, f r2Fixture, head ports.BudgetHead, snapshot ports.BudgetSnapshot) ports.EventID {
	t.Helper()
	if snapshot.Head != head {
		t.Fatal("admission belongs to another head")
	}
	doc, err := record.JSON(ports.BudgetAdmission{BudgetSnapshot: snapshot})
	must(t, err)
	var receipt ports.EventID
	must(t, f.write(f.ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(f.ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.budget_admission',json(?))
        WHERE task_id=? AND run_id=? AND kind='run_prepared' RETURNING id`, doc, fixtureTask, r2Run).Scan(&receipt)
	}))
	return receipt
}

func TestSuccessorCrashAndEffectClaim(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	ctx := f.ctx
	f.claim(t, r2Run)
	loc, err := task.ExecutionLocation(f.run.Binding.Task, f.instance)
	must(t, err)
	head := ports.BudgetHead{Location: loc, Fence: 1, Contract: f.task.Spec.Digest}
	p := ports.BudgetPolicy{MaxAttempts: 1, Verification: ports.VerificationFingerprintV1}
	origin := head
	origin.Location.Local, origin.Location.Key.Task = "prior", "prior"
	s, err := f.SuccessorBudgets().SeedBudget(ctx, successor.History(t, origin, p))
	must(t, err)
	head.Fence++
	advanced, err := f.SuccessorBudgets().ApplyBudgetEvent(ctx, ports.BudgetEvent{Step: ports.BudgetAdvance, Run: ports.BudgetRun{Head: origin}, Next: &head, Receipt: 3, Evidence: successor.Digest("advance")})
	s = advanced.BudgetSnapshot
	must(t, err)
	receiptID := pinFixtureAdmission(t, f, head, s)
	r := ports.BudgetRun{Head: head, Owner: f.run.Binding.Owner, OwnerEpoch: ports.Epoch(receiptID), Kind: f.run.Kind, Run: r2Run}
	session := runtime.ExecutionBudget{Run: r, Ledger: f.SuccessorBudgets(), Journal: f.Local}
	appendNative := func(kind string, e ports.BudgetEvent, abort bool) (out ports.BudgetDelivery, err error) {
		err = f.write(ctx, func(tx *sql.Tx) error {
			doc := map[string]any{"run": r.Run, "step": e.Step, "attempt": 1}
			var dispatch ports.EventID
			if e.Permit != "" {
				if err := tx.QueryRowContext(ctx, "SELECT event_id FROM budget_delivery WHERE run_id=? AND json_extract(decision,'$.Permit')=? AND json_extract(request,'$.Step')='reserve'", r.Run, e.Permit).Scan(&dispatch); err != nil {
					return err
				}
				doc["dispatch_id"], doc["permit"], doc["stage"] = dispatch, e.Permit, ports.BudgetWorker
			}
			if e.Step == ports.BudgetReserve {
				doc["spec_sha256"], doc["input_sha256"] = head.Contract, e.Action.Input
			}
			if e.Result != nil {
				if err := tx.QueryRowContext(ctx, `SELECT id FROM events WHERE run_id=? AND task_id=? AND kind='worker_dispatch_open' ORDER BY id DESC LIMIT 1`,
					r.Run, fixtureTask).Scan(&dispatch); err != nil {
					return err
				}
				doc["dispatch_id"], doc["status"], doc["reported"] = dispatch, e.Result.Worker, true
				if _, err := f.nativeEvent(ctx, tx, fixtureTask, &r.Run, "worker_dispatch_resolved", map[string]any{"dispatch_id": dispatch, "state": ports.EffectApplied}); err != nil {
					return err
				}
			}
			ref, err := f.nativeEvent(ctx, tx, fixtureTask, &r.Run, kind, doc)
			if err != nil {
				return err
			}
			e.Receipt = ref.ID
			if e.Step == ports.BudgetReserve {
				e.Action.Intent = ref.ID
			}
			if e.Result != nil {
				e.Result.Receipt = ref.ID
				if _, err = f.nativeEvent(ctx, tx, fixtureTask, &r.Run, "worker_failure_counted", map[string]any{"dispatch_id": dispatch, "attempt": 1, "execution_failures": 1}); err != nil {
					return err
				}
			}
			out, err = f.QueueBudgetEvidence(ctx, tx, e)
			if err != nil {
				return err
			}
			if abort {
				return context.Canceled
			}
			return nil
		})
		return
	}
	event := func(step ports.BudgetStep) ports.BudgetEvent { return ports.BudgetEvent{Step: step, Run: r} }
	// A committed local intention survives a lost authority acknowledgement.
	// The inventory still has one preparation and the same absolute limits.
	prep := event(ports.BudgetPrepare)
	prep.ExpectedCursor = s.Cursor
	var prepared ports.BudgetDelivery
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared'`, fixtureTask, r2Run).Scan(&prep.Receipt); err != nil {
			return err
		}
		var err error
		prepared, err = f.QueueBudgetEvidence(ctx, tx, prep)
		return err
	}))
	receipt, err := session.Ledger.ApplyBudgetEvent(ctx, prepared.Event)
	must(t, err)
	if receipt.Version != s.Version+1 || receipt.Open != 0 || receipt.Execution.Used != 0 {
		t.Fatal(receipt)
	}
	badPreparation := receipt
	badPreparation.Phase = "reserved"
	if err = f.ConfirmBudgetEvent(ctx, prepared, badPreparation); err == nil {
		t.Fatal("wrong phase activated a run")
	}
	badPreparation = receipt
	badPreparation.Version++
	if err = f.ConfirmBudgetEvent(ctx, prepared, badPreparation); err == nil {
		t.Fatal("wrong authority version activated a run")
	}
	for _, forge := range []func(*ports.BudgetDecision){
		func(d *ports.BudgetDecision) { d.Approved += 3; d.Review.Limit += 3 },
		func(d *ports.BudgetDecision) { d.GrantApplied = "unrelated" },
		func(d *ports.BudgetDecision) { d.Execution.Used++ },
		func(d *ports.BudgetDecision) { d.Cursor = successor.Digest("other cursor") },
	} {
		wrong := receipt
		forge(&wrong)
		if err = f.ConfirmBudgetEvent(ctx, prepared, wrong); err == nil {
			t.Fatal("admission accepted a substituted limit, grant, window or cursor")
		}
	}
	acks, err := session.Reconcile(ctx)
	must(t, err)
	if len(acks) != 1 || acks[0].Version != receipt.Version {
		t.Fatal("replayed preparation")
	}
	again, err := session.Reconcile(ctx)
	must(t, err)
	if len(again) != 0 {
		t.Fatal("acknowledged preparation left pending")
	}
	a := event(ports.BudgetReserve)
	a.Action = ports.BudgetAction{Stage: ports.BudgetWorker, Attempt: 1, Input: successor.Digest("prefix")}
	if _, err = appendNative(string(a.Action.Stage), a, true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	pending, err := f.PendingBudgetEvents(ctx, r)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("outbox survived rollback")
	}
	reserve, err := appendNative(string(a.Action.Stage), a, false)
	must(t, err)
	d, err := session.Ledger.ApplyBudgetEvent(ctx, reserve.Event)
	must(t, err)
	if d.Execution.Reserved != 1 || d.Open != 1 {
		t.Fatal(d)
	}
	for _, forge := range []func(*ports.BudgetDecision){
		func(fake *ports.BudgetDecision) { fake.Phase = "issued" },
		func(fake *ports.BudgetDecision) { fake.Permit = successor.Digest("wrong-dispatch") },
		func(fake *ports.BudgetDecision) { fake.RequestSHA = receipt.RequestSHA },
	} {
		bad := d
		forge(&bad)
		if err = f.ConfirmBudgetEvent(ctx, reserve, bad); err == nil {
			t.Fatal("foreign authority decision accepted")
		}
		pending, err = f.PendingBudgetEvents(ctx, r)
		must(t, err)
		if len(pending) != 1 || pending[0].Key != reserve.Key {
			t.Fatal("rejection discarded pending request")
		}
	}
	// Recover with a second handle. An unknown permit remains reserved across
	// restart and a delayed original receipt settles it once.
	reopened, err := OpenLocal(ctx, f.path, fixtureCodec{}, f.instance, false)
	must(t, err)
	t.Cleanup(func() { reopened.Close() })
	session.Ledger = reopened.SuccessorBudgets()
	acks, err = session.Reconcile(ctx)
	must(t, err)
	if len(acks) != 1 || acks[0].Permit != d.Permit {
		t.Fatal("reserve replay")
	}
	issue := event(ports.BudgetIssue)
	issue.Permit = d.Permit
	rejectWitness := func(name string, msg ports.BudgetEvent, dispatch ports.EventID, attempt ports.Attempt) {
		t.Helper()
		err := f.write(ctx, func(tx *sql.Tx) error {
			ref, err := f.nativeEvent(ctx, tx, fixtureTask, &r.Run, name, map[string]any{
				"dispatch_id": dispatch, "attempt": attempt, "permit": d.Permit, "stage": ports.BudgetWorker, "state": ports.EffectNotIssued,
			})
			if err != nil {
				t.Fatal(err)
			}
			msg.Receipt = ref.ID
			if msg.Result != nil {
				msg.Result.Receipt = ref.ID
			}
			if _, err = f.QueueBudgetEvidence(ctx, tx, msg); err == nil {
				t.Fatal("admitted unbound native receipt", name, dispatch, attempt)
			}
			return context.Canceled
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	rejectWitness("budget_issue_witness", issue, reserve.Event.Receipt+1, 1)
	rejectWitness("budget_issue_witness", issue, reserve.Event.Receipt, 2)
	premature := event(ports.BudgetSettle)
	premature.Permit = d.Permit
	premature.Result = &ports.BudgetResult{Worker: ports.WorkerCompleted, Effect: ports.EffectApplied}
	rejectWitness("worker_finished", premature, reserve.Event.Receipt, 1)
	issued, err := appendNative("budget_issue_witness", issue, false)
	must(t, err)
	if ok, err := session.Claim(ctx, f.run.Binding, issued); err == nil || ok {
		t.Fatal("claim without authority")
	}
	_, err = session.Reconcile(ctx)
	must(t, err)
	var calls atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			claimed, err := session.Claim(ctx, f.run.Binding, issued)
			if err == nil && claimed {
				calls.Add(1)
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		must(t, e)
	}
	if calls.Load() != 1 {
		t.Fatalf("provider calls %d", calls.Load())
	}
	foreign := event(ports.BudgetSettle)
	foreign.Permit = d.Permit
	foreign.Result = &ports.BudgetResult{Effect: ports.EffectNotIssued}
	rejectWitness("worker_dispatch_resolved", foreign, reserve.Event.Receipt+1, 1)
	rejectWitness("worker_finished", premature, reserve.Event.Receipt+1, 1)
	unknown := event(ports.BudgetUnknown)
	unknown.Permit = d.Permit
	_, err = appendNative("budget_effect_unknown", unknown, false)
	must(t, err)
	_, err = session.Reconcile(ctx)
	must(t, err)
	if ok, err := session.Claim(ctx, f.run.Binding, issued); err != nil || ok {
		t.Fatalf("uncertain reissue %v %v", ok, err)
	}
	terminal := event(ports.BudgetSettle)
	terminal.Permit = d.Permit
	terminal.Result = &ports.BudgetResult{Worker: ports.WorkerFailed, Effect: ports.EffectApplied}
	native, err := appendNative("worker_finished", terminal, false)
	must(t, err)
	fault := errors.New("rollback settlement")
	run := func(ctx context.Context, tx *sql.Tx) error {
		q := BudgetQuery(ctx, tx)
		q.Workflow = new(bool)
		if _, err := q.ApplyBudgetEvent(native.Event); err != nil {
			return err
		}
		return fault
	}
	if err = f.write(ctx, func(tx *sql.Tx) error { return run(ctx, tx) }); err == nil {
		t.Fatal("committed interrupted settlement")
	}
	status, err := session.Ledger.ReadBudget(ctx, loc)
	must(t, err)
	if status.Execution.Reserved != 1 || status.Execution.Used != 0 || status.Open != 1 {
		t.Fatalf("rollback %+v", status)
	}
	acks, err = session.Reconcile(ctx)
	must(t, err)
	if len(acks) != 1 || acks[0].Execution.Used != 1 || acks[0].Open != 0 || acks[0].Execution.Reserved != 0 {
		t.Fatalf("settled %+v", acks)
	}
	again, err = session.Reconcile(ctx)
	must(t, err)
	if len(again) != 0 || calls.Load() != 1 {
		t.Fatal("late repeat changed effect count")
	}
}

func TestSuccessorVerificationStartBinding(t *testing.T) {
	for _, stage := range []ports.BudgetStage{ports.BudgetChecks, ports.BudgetReviewCall} {
		t.Run(string(stage), func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			ctx := f.ctx
			f.claim(t, r2Run)
			site, err := task.ExecutionLocation(f.run.Binding.Task, f.instance)
			must(t, err)
			head := ports.BudgetHead{Location: site, Fence: 1, Contract: f.task.Spec.Digest}
			p := ports.BudgetPolicy{MaxAttempts: 2, Verification: ports.VerificationFingerprintV1, ReviewLimit: 2, Reviewer: successor.Digest("reviewer")}
			old := successor.Source("old", site.Site)
			old.Contract = head.Contract
			_, err = f.SuccessorBudgets().SeedBudget(ctx, successor.History(t, old, p))
			must(t, err)
			head.Fence++
			initial, err := f.SuccessorBudgets().ApplyBudgetEvent(ctx, ports.BudgetEvent{Step: ports.BudgetAdvance, Run: ports.BudgetRun{Head: old},
				Next: &head, NextReviewer: p.Reviewer, Receipt: 3, Evidence: successor.Digest("transfer")})
			must(t, err)
			ref := pinFixtureAdmission(t, f, head, initial.BudgetSnapshot)
			b := ports.BudgetRun{Head: head, Owner: f.run.Binding.Owner, OwnerEpoch: ports.Epoch(ref), Kind: f.run.Kind, Run: r2Run}
			must(t, f.write(ctx, func(tx *sql.Tx) error {
				_, err := f.ApplyLocalBudgetEvidence(ctx, tx, ports.BudgetEvent{Step: ports.BudgetPrepare, Run: b, Receipt: ref, ExpectedCursor: initial.Cursor})
				return err
			}))
			doc := map[string]any{"owner": b.Owner, "owner_epoch": b.OwnerEpoch, "attempt": 1, "source": "checks",
				"input_sha256": successor.Digest("input"), "product_id": successor.Product("candidate"), "input_revision": 2}
			kind := "checks_started"
			if stage == ports.BudgetReviewCall {
				kind = "review_call_started"
				doc["source"], doc["phase"], doc["format_attempt"] = "reviewer", ports.ReviewInitial, 0
				doc["round"], doc["config_sha256"] = 1, p.Reviewer
			}
			var reserve ports.BudgetDelivery
			must(t, f.write(ctx, func(tx *sql.Tx) error {
				if stage == ports.BudgetReviewCall {
					if _, err := f.event(ctx, tx, fixtureTask, &b.Run, "review_round", doc); err != nil {
						return err
					}
				}
				intent, err := f.event(ctx, tx, fixtureTask, &b.Run, "verification_dispatch_open", doc)
				if err != nil {
					return err
				}
				reserve, err = f.issueRetry(ctx, tx, b, intent.ID, stage)
				return err
			}))
			doc["dispatch_id"] = reserve.Event.Receipt
			start := func() error {
				return f.write(ctx, func(tx *sql.Tx) error {
					witness, err := f.nativeEvent(ctx, tx, fixtureTask, &b.Run, kind, doc)
					if err != nil {
						return err
					}
					_, err = f.ApplyLocalBudgetEvidence(ctx, tx, ports.BudgetEvent{Run: b, Step: ports.BudgetIssue,
						Receipt: witness.ID, Permit: reserve.Decision.Permit})
					return err
				})
			}
			conflicts := map[string]any{"product_id": successor.Product("other"), "owner": "other", "owner_epoch": b.OwnerEpoch + 1,
				"input_sha256": successor.Digest("other")}
			if stage == ports.BudgetReviewCall {
				conflicts["round"], conflicts["member_id"], conflicts["phase"], conflicts["format_attempt"] = 2, "another", ports.ReviewResponse, 1
			}
			for field, value := range conflicts {
				prior, ok := doc[field]
				doc[field] = value
				if err := start(); !record.Is(err, ports.ErrBindingChanged) {
					t.Fatalf("wrong %s in %s: %v", field, kind, err)
				}
				if ok {
					doc[field] = prior
				} else {
					delete(doc, field)
				}
			}
			must(t, start())
			if stage == ports.BudgetChecks {
				checkRejectedDisposition(t, f, b, reserve, doc)
			}
		})
	}
}

func checkRejectedDisposition(t *testing.T, f r2Fixture, run ports.BudgetRun, intent ports.BudgetDelivery, doc map[string]any) {
	t.Helper()
	ctx := f.ctx
	witness, err := f.IssueBudgetEffect(ctx, f.run.Binding, run, ports.BudgetChecks, intent.Event.Receipt)
	must(t, err)
	ok, err := f.ClaimBudgetEffect(ctx, f.run.Binding, witness)
	must(t, err)
	if !ok {
		t.Fatal("original batch not claimed")
	}
	code := ports.ErrProductChanged
	issue, err := contract.CheckBatchVerificationIssue(code)
	must(t, err)
	dispatch := intent.Event.Receipt
	d := ports.VerificationDisposition{Run: run.Run, Attempt: 1, Product: intent.Event.Action.Product, InputRevision: 2,
		Dispatch: &dispatch, Policy: ports.VerificationFingerprintV1, Action: "controller_review", Issues: []ports.VerificationIssue{issue}}
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		doc["passed"], doc["failure"] = false, code
		for _, name := range []string{"checks_finished", "verification_dispatch_resolved"} {
			if _, err := f.nativeEvent(ctx, tx, fixtureTask, &run.Run, name, doc); err != nil {
				return err
			}
		}
		return nil
	}))
	submit := func(disposition ports.VerificationDisposition, checks ports.BudgetCheckResult) error {
		return f.write(ctx, func(tx *sql.Tx) error {
			ref, err := f.nativeEvent(ctx, tx, fixtureTask, &run.Run, ports.VerificationDispositionEvent, disposition)
			if err != nil {
				return err
			}
			_, err = f.ApplyLocalBudgetEvidence(ctx, tx, ports.BudgetEvent{Run: run, Receipt: ref.ID, Step: ports.BudgetSettle, Permit: intent.Decision.Permit,
				Result: &ports.BudgetResult{Effect: ports.EffectApplied, Receipt: ref.ID, Checks: &checks}})
			return err
		})
	}
	if err := submit(d, ports.BudgetCheckResult{Passed: true}); !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("negative disposition treated as a pass: %v", err)
	}
	wrong := d
	wrong.Issues = []ports.VerificationIssue{issue}
	wrong.Issues[0].Attribution = ports.VerificationImplementation
	if err := submit(wrong, ports.BudgetCheckResult{Failure: &code}); !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("changed attribution admitted: %v", err)
	}
	must(t, submit(d, ports.BudgetCheckResult{Failure: &code}))
	snap, err := f.SuccessorBudgets().ReadBudget(ctx, run.Head.Location)
	must(t, err)
	if snap.Open != 0 || snap.Verification.Reserved != 0 || snap.Verification.Total != 0 || snap.Verification.Series != intent.Decision.Verification.Series {
		t.Fatalf("batch failure changed the window: %+v", snap.Verification)
	}
}

func TestSuccessorNativeAbsenceAndStop(t *testing.T) {
	for _, branch := range []string{"before_exec", "no_launch", "launch_unknown", "stopped_in_flight", "then_stopped"} {
		t.Run(branch, func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			ctx := f.ctx
			spec, err := os.ReadFile("../../../../testdata/compat/core/spec-current.golden.json")
			must(t, err)
			spec, err = contract.CanonicalJSON(spec)
			must(t, err)
			frozen, err := contract.ReadFrozenTask(spec, contract.SHA256(spec), ports.Repository{}, "")
			must(t, err)
			var reviewer any
			if frozen.Reviewer != nil {
				reviewer = string(frozen.Reviewer.Document)
			}
			f.execFixture(t, ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,repo_root=?,repo_key=?,base_commit=?,reviewer_json=? WHERE id=?`,
				string(frozen.Document), frozen.Digest, frozen.Repo.Root, frozen.Repo.Key, frozen.Base, reviewer, fixtureTask)
			row, err := f.Task(ctx, fixtureTask)
			must(t, err)
			f.run.Binding.Task = row.Summary.Task
			actor := ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}
			launch := ports.LaunchIntent{Run: f.run.Binding, Spec: row.Spec.Digest, Token: successor.Digest("launch"), Launcher: actor}
			must(t, f.ReserveRunLaunch(ctx, launch))
			stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
			switch branch {
			case "no_launch", "launch_unknown":
				effect := ports.EffectNotIssued
				if branch == "launch_unknown" {
					effect = ports.EffectUnknown
				}
				_, err = f.SettleRunLaunch(ctx, ports.LaunchSettlement{Intent: launch, State: effect})
				must(t, err)
			default:
				claim := ports.RunClaim{TaskID: fixtureTask, RunID: r2Run, Identity: actor, LaunchToken: launch.Token}
				must(t, f.MarkRunStarted(ctx, claim))
				f.run, err = f.ClaimRun(ctx, claim)
				must(t, err)
				f.run.Binding.Attempt = 1
				_, err = f.FreezeInputs(ctx, f.run.Binding)
				must(t, err)
				if branch != "stopped_in_flight" {
					reason := ports.ErrorCode("WORKER_BLOCKED")
					taskRow := f.current(t)
					_, err = f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &reason, ExpectedRevision: taskRow.Revision, Stage: []byte(`{"stage_id":"implement","turn":1,"execution_failures":0}`)})
					must(t, err)
				}
				if branch != "before_exec" {
					_, err = f.RequestStop(ctx, stop)
					must(t, err)
					must(t, f.SettleStop(ctx, stop, ports.ProcessExited))
				}
			}
			target := row.Summary.Task
			src, err := f.ReadTakeoverSource(ctx, target)
			if branch == "launch_unknown" {
				if err == nil {
					t.Fatal("effect unknown accepted")
				}
				return
			}
			must(t, err)
			if src.Evidence.AbsenceProof <= 0 || src.Evidence.Materials == "" || src.Evidence.NoDispatchProof <= 0 || src.Evidence.Product != nil {
				t.Fatal("incomplete negative evidence")
			}
			if branch == "no_launch" && src.Evidence.AbsenceReason != "launch_not_issued" {
				t.Fatal(src.Evidence.AbsenceReason)
			}
			loc, err := task.ExecutionLocation(target, f.instance)
			must(t, err)
			h := ports.BudgetHead{Location: loc, Contract: row.Spec.Digest, Fence: 1}
			events, err := f.ReadBudgetHistory(ctx, h, src.Snapshot.Version)
			must(t, err)
			d, err := f.SuccessorBudgets().SeedBudget(ctx, events)
			must(t, err)
			if d.Open != 0 || d.Execution.Total != 0 || d.Verification.Total != 0 || d.Review.Total != 0 {
				t.Fatal(d)
			}
		})
	}
}

func TestSuccessorUnabridgedSourceRead(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	_, err := f.FreezeInputs(f.ctx, f.run.Binding)
	must(t, err)
	row, err := f.Task(f.ctx, fixtureTask)
	must(t, err)
	reason := ports.ErrorCode("WORKER_BLOCKED")
	next := "blocked"
	_, err = f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &reason, NextStep: &next, ExpectedRevision: row.Revision,
		Stage: []byte(`{"stage_id":"implement","turn":1,"execution_failures":0}`)})
	must(t, err)
	for i := 0; i < 130; i++ {
		f.execFixture(t, f.ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'fixture_note',?,0)`,
			fixtureTask, r2Run, fmt.Sprintf(`{"n":%d}`, i))
	}
	src, err := f.ReadTakeoverSource(f.ctx, f.task.Summary.Task)
	must(t, err)
	public := f.task.Summary.Task
	public.ID = "task-00000000000000000000000000000071"
	local := fixtureTask
	placement := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: f.instance, Node: ports.NodeBinding{Cluster: "fixture", Node: "active", Instance: "registration"}}
	public.Node, public.LocalTaskID = &placement.Node, &local
	mapped, err := f.ReadPlacedTakeoverSource(f.ctx, public, placement)
	must(t, err)
	if mapped.Evidence.Location.Key.Task != public.ID || mapped.Evidence.Location.Local != local || mapped.Evidence.Binding.Task != public.ID || mapped.Task.Summary.Task.ID != public.ID {
		t.Fatal("cluster id mapping lost")
	}
	wrong := placement
	wrong.Node.Instance = "other"
	if _, err = f.ReadPlacedTakeoverSource(f.ctx, public, wrong); err == nil {
		t.Fatal("stale placement accepted")
	}
	if src.Evidence.Version.LastEvent <= 130 || src.Evidence.ProductStatus != "absent" || src.Evidence.AbsenceProof <= 0 ||
		src.Evidence.NoDispatchProof <= 0 || src.Evidence.Materials == "" || src.Evidence.Materials != src.Evidence.Binding.InputDigest ||
		src.Evidence.Version.Idle == "" || src.Evidence.Version.History == "" {
		t.Fatalf("incomplete source %+v", src.Evidence)
	}
	f.execFixture(t, f.ctx, `UPDATE events SET detail_json='{"n":-1}' WHERE id=(SELECT MIN(id) FROM events WHERE task_id=? AND kind='fixture_note')`, fixtureTask)
	fresh, err := f.ReadTakeoverSource(f.ctx, f.task.Summary.Task)
	must(t, err)
	if src.Evidence.Version.History == fresh.Evidence.Version.History || src.Evidence.Version.LastEvent != fresh.Evidence.Version.LastEvent {
		t.Fatal("relied on event count or recent window")
	}
	f.execFixture(t, f.ctx, `UPDATE runs SET phase='running' WHERE id=?`, r2Run)
	if _, err = f.ReadTakeoverSource(f.ctx, f.task.Summary.Task); err == nil {
		t.Fatal("resumed source accepted")
	}
}

func nativeSuccessorFixture(t *testing.T) (r2Fixture, ports.TaskRecord, ports.BudgetHead) {
	t.Helper()
	f := newR2Fixture(t, false, nil)
	ctx := f.ctx
	doc, err := os.ReadFile("../../../../testdata/compat/core/spec-current.golden.json")
	must(t, err)
	doc, err = contract.CanonicalJSON(doc)
	must(t, err)
	spec, err := contract.ReadFrozenTask(doc, contract.SHA256(doc), ports.Repository{}, "")
	must(t, err)
	var effective any
	if spec.Reviewer != nil {
		effective = string(spec.Reviewer.Document)
	}
	f.execFixture(t, ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,repo_root=?,repo_key=?,base_commit=?,reviewer_json=? WHERE id=?`,
		string(spec.Document), spec.Digest, spec.Repo.Root, spec.Repo.Key, spec.Base, effective, fixtureTask)
	row, err := f.Task(ctx, fixtureTask)
	must(t, err)
	f.run.Binding.Task = row.Summary.Task
	f.task = row
	loc, err := task.ExecutionLocation(row.Summary.Task, f.instance)
	must(t, err)
	head := ports.BudgetHead{Location: loc, Contract: spec.Digest, Fence: 4}
	identity := ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}
	intent := ports.LaunchIntent{Run: f.run.Binding, Spec: spec.Digest, Token: successor.Digest("fixture-launch"), Launcher: identity}
	must(t, f.ReserveRunLaunch(ctx, intent))
	claim := ports.RunClaim{TaskID: fixtureTask, RunID: r2Run, Identity: identity, LaunchToken: intent.Token}
	must(t, f.MarkRunStarted(ctx, claim))
	f.run, err = f.ClaimRun(ctx, claim)
	must(t, err)
	f.run.Binding.Attempt = 1
	row, err = f.Task(ctx, fixtureTask)
	must(t, err)
	return f, row, head
}

func TestSuccessorNativeSeedLocksHistory(t *testing.T) {
	f, row, head := nativeSuccessorFixture(t)
	ctx := f.ctx
	// Import executions that predate admission. Use the task's original
	// dispatch and retry interfaces for the entire run, with no injected
	// journal, authority decision or provider permit.
	var tail ports.AttemptBoundary
	for i, status := range []ports.WorkerStatus{ports.WorkerFailed, ports.WorkerCompleted} {
		b := f.run.Binding
		b.Attempt = ports.Attempt(i + 1)
		snapshot, err := f.FreezeInputs(ctx, b)
		must(t, err)
		hash := successor.Digest(fmt.Sprint("payload-", i))
		intent, err := f.OpenDispatch(ctx, ports.DispatchIntent{Run: b, Inputs: snapshot, SpecSHA: head.Contract, CriteriaSHA: hash, ContractViewSHA: hash, PromptSHA: hash})
		must(t, err)
		progress := func(name string, doc map[string]any) {
			doc["dispatch_id"], doc["attempt"] = intent.Ref.ID, b.Attempt
			body, err := record.JSON(doc)
			must(t, err)
			must(t, f.SaveProgress(ctx, ports.RunProgress{Run: b, Event: &ports.Event{Kind: name, Detail: record.Document(body)}}))
		}
		tail = ports.AttemptBoundary{AttemptIdentity: ports.AttemptIdentity{Task: b.Task.ID, AttemptSelector: ports.AttemptSelector{Run: b.RunID, Attempt: b.Attempt}}, Dispatch: intent.Ref.ID,
			Snapshot: &ports.AttemptSnapshot{Base: row.Spec.Base, Tree: row.Spec.Base, Head: row.Spec.Base, Product: successor.Product("tail")}, Artifact: successor.Digest("after")}
		progress("worker_started", map[string]any{})
		must(t, f.ResolveDispatch(ctx, intent, ports.EffectApplied, nil))
		progress("worker_finished", map[string]any{"status": status, "reported": true})
		if status == ports.WorkerFailed {
			progress("worker_failure_counted", map[string]any{"execution_failures": 1})
		}
		f.run.Binding = b
	}
	raw, err := record.JSON(tail)
	must(t, err)
	must(t, f.SaveProgress(ctx, ports.RunProgress{Run: f.run.Binding, Event: &ports.Event{Kind: ports.AttemptAfterEvent, Detail: record.Document(raw)}}))
	stop := ports.ErrorCode("WORKER_BLOCKED")
	_, err = f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &stop, ExpectedRevision: row.Revision,
		Stage: []byte(`{"stage_id":"implement","turn":2,"execution_failures":1}`)})
	must(t, err)
	snap, err := f.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	source, err := f.ReadTakeoverSource(ctx, row.Summary.Task)
	must(t, err)
	if source.Evidence.Product == nil || !source.Evidence.Product.SnapshotOnly || source.Evidence.Product.ID != tail.Snapshot.Product || source.Evidence.Product.Dispatch != tail.Dispatch {
		t.Fatalf("lost terminal snapshot %+v", source.Evidence)
	}
	history, err := f.ReadBudgetHistory(ctx, head, snap.Version)
	must(t, err)
	if len(history.Runs) != 1 || len(history.Runs[0].Events) != 7 {
		t.Fatal("partial run inventory")
	}
	snapshot, err := f.SeedCurrentBudget(ctx, head, snap.Version)
	must(t, err)
	if snapshot.Execution.Used != 1 || snapshot.Execution.Reserved != 0 || snapshot.Open != 0 {
		t.Fatalf("native consumption %+v", snapshot)
	}
	preview := successor.VerifyStandaloneRead(t, ctx, func() (ports.TaskRecord, task.StallObservation, task.TakeoverEvidence, []ports.Participation) {
		fresh, err := f.ReadTakeoverSource(ctx, row.Summary.Task)
		must(t, err)
		budget, err := f.SuccessorBudgets().ReadBudget(ctx, fresh.Evidence.Location)
		must(t, err)
		fresh.Evidence.Version.Budget = budget.Cursor
		s := fresh.Snapshot
		obs := task.StallObservation{Facts: s.Facts, Goal: s.Objective, Checks: s.Checks, Watermark: s.Version.Latest}
		return fresh.Task, obs, fresh.Evidence, fresh.Inventory
	})
	if preview.Product != tail.Snapshot.Product || preview.Dispatch != tail.Dispatch || preview.Attempt != 2 {
		t.Fatal("preview lost the final native producer")
	}
	for _, damage := range []string{
		"json_set(detail_json,'$.dispatch_id',0)",
		"json_set(detail_json,'$.generation',1)",
		"json_set(detail_json,'$.attempt',1)",
		"json_set(detail_json,'$.snapshot','invalid')",
	} {
		f.execFixture(t, ctx, "UPDATE events SET detail_json="+damage+" WHERE task_id=? AND run_id=? AND kind=?", fixtureTask, r2Run, ports.AttemptAfterEvent)
		if _, err = f.ReadTakeoverSource(ctx, row.Summary.Task); err == nil {
			t.Fatal("invalid snapshot classified as absent", damage)
		}
		f.execFixture(t, ctx, "UPDATE events SET detail_json=? WHERE task_id=? AND run_id=? AND kind=?", raw, fixtureTask, r2Run, ports.AttemptAfterEvent)
	}
	// Keep the same retry sequence and its final worker reports. Only the
	// original resolution can establish that an attempt had no effect.
	f.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.state',?)
		WHERE task_id=? AND run_id=? AND kind='worker_dispatch_resolved' AND json_extract(detail_json,'$.attempt')=1`,
		ports.EffectUnknown, fixtureTask, r2Run)
	if _, err = f.ReadBudgetHistory(ctx, head, snap.Version); err == nil {
		t.Fatal("unknown dispatch admitted from a later worker report")
	}
	f.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.state',?)
		WHERE task_id=? AND run_id=? AND kind='worker_dispatch_resolved' AND json_extract(detail_json,'$.attempt')=1`,
		ports.EffectApplied, fixtureTask, r2Run)
	_, err = f.ReadBudgetHistory(ctx, head, snap.Version)
	must(t, err)
	f.execFixture(t, ctx, `UPDATE tasks SET revision=revision+1 WHERE id=?`, fixtureTask)
	if _, err = f.SeedCurrentBudget(ctx, head, snap.Version); err == nil {
		t.Fatal("seed after stale revision")
	}
	f.execFixture(t, ctx, `DELETE FROM events WHERE task_id=? AND run_id=? AND kind='worker_finished' AND json_extract(detail_json,'$.attempt')=1`, fixtureTask, r2Run)
	snap, err = f.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	if _, err = f.ReadBudgetHistory(ctx, head, snap.Version); err == nil {
		t.Fatal("missing terminal evidence counted as zero")
	}
}

// Replay an actual pre-ledger run. None of these native receipts has a budget
// delivery. In particular the completed review is joined to reviews by ID.
func TestSuccessorImportDecisionsAndNativeReview(t *testing.T) {
	for _, mode := range []string{"same_run", "later_question", "absolute_limit"} {
		t.Run(mode, func(t *testing.T) { exerciseReviewApproval(t, mode) })
	}
}

func exerciseReviewApproval(t *testing.T, mode string) {
	f, row, head := nativeSuccessorFixture(t)
	ctx := f.ctx
	current := f.run.Binding
	config, err := contract.NormalizeReviewerOverride(ports.JSONDocument(`{"agent":{"kind":"codex"},"max_review_rounds":1}`))
	must(t, err)
	f.execFixture(t, ctx, `UPDATE tasks SET reviewer_json=? WHERE id=?`, string(config.Document), fixtureTask)
	row, err = f.Task(ctx, fixtureTask)
	must(t, err)
	policy, err := task.SuccessorBudgetPolicy(row.Spec, row.Reviewer)
	must(t, err)
	var key ports.VerificationIssueKey
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		event := func(kind string, entry any) ports.EventID {
			ref, err := f.event(ctx, tx, fixtureTask, &current.RunID, kind, entry)
			must(t, err)
			return ref.ID
		}
		product := successor.Product("actual")
		input := successor.Digest("inputs")
		worker := event("worker_dispatch_open", map[string]any{"attempt": 1, "spec_sha256": head.Contract, "input_sha256": input})
		event("worker_started", map[string]any{"dispatch_id": worker, "attempt": 1})
		event("worker_dispatch_resolved", map[string]any{"dispatch_id": worker, "state": ports.EffectApplied})
		event("worker_finished", map[string]any{"dispatch_id": worker, "attempt": 1, "reported": true, "status": ports.WorkerCompleted})
		issues := []task.GuardrailViolation{{Rule: "protected", Path: "fixture", Change: "modified"}}
		observed := event("guardrail_violation", map[string]any{"attempt": 1, "product_id": product, "input_revision": 0, "input_sha256": input, "violations": issues})
		signature, err := contract.Digest([]string{"protected", "fixture", "modified"})
		if err != nil {
			return err
		}
		issue, err := contract.GuardrailVerificationIssue(signature)
		if err != nil {
			return err
		}
		issue.AutoReworks = 1
		key = issue.VerificationIssueKey
		disposition := ports.VerificationDisposition{Run: r2Run, Attempt: 1, Product: product, Guardrail: &observed, Policy: policy.Verification, Issues: []ports.VerificationIssue{issue},
			Action: "worker_rework", Reason: "verification_retry_available", RepairAuthorized: true, Responsible: "worker"}
		event(ports.VerificationDispositionEvent, disposition)
		return nil
	}))
	current.Attempt = 2
	product := successor.Product("fixed")
	snapIn, err := f.FreezeInputs(ctx, current)
	must(t, err)
	input := snapIn.Digest
	dispatch, err := f.OpenCheckDispatch(ctx, ports.CheckRequest{Binding: current, Worktree: *row.Worktree, Snapshot: &product,
		Inputs: snapIn, Criteria: row.Spec.Contract.Acceptance})
	must(t, err)
	bind := ports.ProofBinding{TaskID: fixtureTask, RunID: &current.RunID, Attempt: &current.Attempt, ProductID: &product, Base: &row.Spec.Base, Input: &snapIn}
	set := ports.CheckSet{Run: current, Binding: bind, Dispatch: &dispatch, ExpectedInputs: snapIn, Passed: true}
	for _, criterion := range row.Spec.Contract.Acceptance {
		if criterion.Kind != ports.CommandCriterion {
			continue
		}
		receipt := ports.CheckReceipt{Criterion: criterion.ID, State: "passed", Proof: ports.ProofRef{Source: ports.ProofHostCheck,
			Instance: f.instance, Event: &dispatch, Binding: bind}}
		for _, arg := range criterion.Checks {
			receipt.Invocations = append(receipt.Invocations, ports.CheckInvocation{Argv: arg, Passed: true})
		}
		digest, err := contract.CheckEvidenceDigest(row.Spec, bind, receipt)
		must(t, err)
		receipt.Proof.ReceiptID = string(digest)
		set.Receipts = append(set.Receipts, receipt)
	}
	must(t, f.SaveChecks(ctx, set))
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		event := func(kind string, entry any) ports.EventID {
			ref, err := f.event(ctx, tx, fixtureTask, &current.RunID, kind, entry)
			must(t, err)
			return ref.ID
		}
		review := event("verification_dispatch_open", map[string]any{"source": "reviewer", "attempt": 2, "product_id": product, "input_sha256": input,
			"phase": ports.ReviewInitial, "round": 1, "format_attempt": 0, "config_sha256": policy.Reviewer, "prompt_sha256": successor.Digest("review")})
		event("verification_dispatch_resolved", map[string]any{"source": "reviewer", "dispatch_id": review, "attempt": 2, "round": 1, "phase": ports.ReviewInitial})
		var rid int64
		if err = tx.QueryRowContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
            VALUES(?,?,1,'codex','request_changes','{"verdict":"request_changes"}',?,?,0) RETURNING id`, fixtureTask, r2Run, product, policy.Reviewer).Scan(&rid); err != nil {
			return err
		}
		event("review_result_recorded", map[string]any{"attempt": 2, "review_id": rid, "product_id": product, "round": 1, "verdict": "request_changes"})
		return nil
	}))
	stop := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
	pause := func(prompt string) {
		_, err = f.SettleRun(ctx, ports.RunOutcome{Run: current, State: "blocked", Reason: &stop, ExpectedRevision: row.Revision, ReviewQuestion: prompt,
			Stage: []byte(`{"stage_id":"review","turn":2,"execution_failures":0,"verification_failures":0,"review_rework_rounds":1}`)})
		must(t, err)
		row = f.current(t)
	}
	if mode != "same_run" {
		pause("")
		if mode == "absolute_limit" {
			snapshot, err := f.ReadStallSnapshot(ctx, row.Summary.Task, nil)
			must(t, err)
			_, err = f.SeedCurrentBudget(ctx, head, snapshot.Version)
			must(t, err)
		}
		prep := ports.RunPreparation{Task: row.Summary.Task, RunID: r2Next, Kind: ports.RunResume, ExpectedRowRevision: row.Revision, Frozen: row.Spec}
		wait, err := f.PrepareRun(ctx, prep)
		must(t, err)
		if mode == "later_question" && (wait.Preparation.ReviewContinuation == nil || wait.Preparation.ReviewContinuation.RunID != r2Run || wait.Preparation.ReviewContinuation.Used != 1) {
			t.Fatal("missing original verdict lineage")
		}
		launch := ports.LaunchIntent{Run: wait.Binding, Spec: row.Spec.Digest, Token: successor.Digest("resume-review-budget"), Launcher: ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}}
		must(t, f.ReserveRunLaunch(ctx, launch))
		claim := ports.RunClaim{TaskID: fixtureTask, RunID: r2Next, Identity: launch.Launcher, LaunchToken: launch.Token}
		must(t, f.MarkRunStarted(ctx, claim))
		f.run, err = f.ClaimRun(ctx, claim)
		must(t, err)
		current = f.run.Binding
		current.Attempt = 1
		_, err = f.FreezeInputs(ctx, current)
		must(t, err)
		row = f.current(t)
	}
	pause("Review budget")
	pending, err := f.Questions(ctx, &current.Task.ID, nil)
	must(t, err)
	if len(pending) != 1 || pending[0].Kind != ports.ReviewBudgetQuestion {
		t.Fatalf("missing review question %+v", pending)
	}
	approved, err := f.RecordAnswer(ctx, fixtureTask, ports.AnswerRequest{QuestionID: pending[0].ID, Answer: "3", Actor: ports.Caller{Authority: ports.LocalAuthority, Principal: "operator", Origin: ports.OriginCLI}})
	must(t, err)
	if approved.Decision == nil {
		t.Fatal("answer missing actor")
	}
	if mode == "absolute_limit" {
		bound, err := f.SuccessorBudgets().ReadBudget(ctx, head.Location)
		must(t, err)
		if bound.Review.Used != 1 || bound.Review.Limit != 1 || bound.Pending != 3 || bound.Open != 0 {
			t.Fatal(bound)
		}
		return
	}
	snap, err := f.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	replay, err := f.ReadBudgetHistory(ctx, head, snap.Version)
	must(t, err)
	if mode == "later_question" {
		if len(replay.Runs) != 2 || len(replay.Runs[1].Events) != 2 || replay.Runs[1].Events[1].Grant == nil || replay.Runs[1].Events[1].Grant.VerdictRun != r2Run {
			t.Fatal("missing resume approval")
		}
		decision, err := f.SeedCurrentBudget(ctx, head, snap.Version)
		must(t, err)
		if decision.Pending != 3 || decision.Review.Used != 1 || decision.Review.Total != 1 {
			t.Fatal(decision)
		}
		return
	}
	if len(replay.Runs) != 1 || len(replay.Runs[0].Events) != 13 {
		t.Fatalf("replay missing decisions: %+v", replay.Runs)
	}
	d, err := f.SeedCurrentBudget(ctx, head, snap.Version)
	must(t, err)
	if d.Open != 0 || d.Execution.Used != 0 || d.Verification.Used != 0 || d.Verification.Total != 1 || d.Review.Used != 1 || d.Pending != 3 || d.Approved != 0 || d.Review.Limit != 1 {
		t.Fatal(d)
	}
	usage, err := f.SuccessorBudgets().BudgetIssueUsage(ctx, head.Location, key)
	must(t, err)
	if usage.AutoReworks != 1 {
		t.Fatal(usage)
	}
	// Claiming the same durable answer on the first eligible preparation
	// installs an absolute limit. A lost reply cannot add the increment twice.
	next := replay.Runs[0].Events[0].Run
	next.Run, next.Kind, next.OwnerEpoch = r2Next, ports.RunResume, next.OwnerEpoch+1
	prepared := ports.BudgetEvent{Run: next, Step: ports.BudgetPrepare, ExpectedCursor: d.Cursor, Receipt: replay.Runs[0].Settled + 1,
		Evidence: successor.Digest("next-preparation")}
	// A decision answer follows settlement. A putative preparation earlier
	// than (or colliding with) its event cannot claim that grant.
	if _, err = f.SuccessorBudgets().ApplyBudgetEvent(ctx, prepared); err == nil {
		t.Fatal("stale preparation consumed a later approval")
	}
	stream := replay.Runs[0].Events
	prepared.Receipt = stream[len(stream)-1].Receipt + 1
	for range 2 {
		applied, err := f.SuccessorBudgets().ApplyBudgetEvent(ctx, prepared)
		must(t, err)
		if applied.Pending != 0 || applied.Approved != 3 || applied.Review.Used != 1 || applied.Review.Limit != 4 || applied.GrantApplied != approved.ID {
			t.Fatal(applied)
		}
	}
	f.execFixture(t, ctx, `UPDATE questions SET answer='-1' WHERE id=?`, approved.ID)
	if _, err = f.ReadBudgetHistory(ctx, head, snap.Version); err == nil {
		t.Fatal("unparseable increment imported")
	}
	f.execFixture(t, ctx, `UPDATE questions SET answer=? WHERE id=?`, *approved.Answer, approved.ID)
	f.execFixture(t, ctx, `UPDATE checks SET receipt_id='different' WHERE task_id=? AND run_id=?`, fixtureTask, r2Run)
	if _, err = f.ReadBudgetHistory(ctx, head, snap.Version); err == nil {
		t.Fatal("changed command receipt accepted")
	}
	f.execFixture(t, ctx, `UPDATE checks SET receipt_id=? WHERE task_id=? AND run_id=?`, set.Receipts[0].Proof.ReceiptID, fixtureTask, r2Run)
	if _, err = f.ReadBudgetHistory(ctx, head, snap.Version); err != nil {
		t.Fatal(err)
	}
	f.execFixture(t, ctx, `DELETE FROM events WHERE task_id=? AND run_id=? AND kind=?`, fixtureTask, r2Run, ports.VerificationDispositionEvent)
	snap, err = f.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	if _, err = f.ReadBudgetHistory(ctx, head, snap.Version); err == nil {
		t.Fatal("lost fingerprint evidence treated as zero")
	}
}

// Use the normal preparation, claim, dispatch, permission, terminal receipt
// and settlement contracts. There is no direct counter update in this test.
func preparedSuccessorLaunch(t *testing.T) (r2Fixture, ports.RunRecord, ports.LaunchIntent) {
	t.Helper()
	f, row, head := nativeSuccessorFixture(t)
	ctx := f.ctx
	policy, err := task.SuccessorBudgetPolicy(row.Spec, row.Reviewer)
	must(t, err)
	state := ports.ErrorCode("WORKER_BLOCKED")
	_, err = f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &state, ExpectedRevision: row.Revision,
		Stage: []byte(`{"stage_id":"implement","turn":1,"execution_failures":0}`)})
	must(t, err)
	row = f.current(t)
	_, err = f.SuccessorBudgets().SeedBudget(ctx, successor.History(t, head, policy))
	must(t, err)
	p := ports.RunPreparation{Task: row.Summary.Task, RunID: r2Next, Kind: ports.RunResume, ExpectedRowRevision: row.Revision, Frozen: row.Spec}
	wait, err := f.PrepareRun(ctx, p)
	must(t, err)
	if wait.Preparation == nil || !wait.Preparation.RetryPending || wait.Preparation.Admission == nil {
		t.Fatalf("claim not fenced: %+v", wait.Preparation)
	}
	who := ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}
	launch := ports.LaunchIntent{Run: wait.Binding, Spec: row.Spec.Digest, Token: successor.Digest("prepare-release"), Launcher: who}
	return f, wait, launch
}

func TestSuccessorBeforeOwnerInstallation(t *testing.T) {
	for _, mode := range []string{"not_issued", "stop_before_reservation", "unknown", "stop_during_reservation"} {
		t.Run(mode, func(t *testing.T) {
			f, wait, launch := preparedSuccessorLaunch(t)
			ctx := f.ctx
			loc := wait.Preparation.Admission.Head.Location
			before, err := f.SuccessorBudgets().ReadBudget(ctx, loc)
			must(t, err)
			if mode != "stop_before_reservation" {
				must(t, f.ReserveRunLaunch(ctx, launch))
			}
			switch mode {
			case "stop_before_reservation", "stop_during_reservation":
				stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &wait.Binding.RunID}
				_, err := f.RequestStop(ctx, stop)
				must(t, err)
				must(t, f.SettleStop(ctx, stop, ports.ProcessExited))
				must(t, f.SettleStop(ctx, stop, ports.ProcessExited))
			default:
				set := ports.LaunchSettlement{Intent: launch, State: ports.EffectNotIssued}
				if mode == "unknown" {
					set.State = ports.EffectUnknown
				}
				for range 2 {
					receipt, err := f.SettleRunLaunch(ctx, set)
					must(t, err)
					if receipt.State != set.State {
						t.Fatal("wrong launch receipt", receipt)
					}
				}
			}
			row := f.current(t)
			run, err := f.Run(ctx, r2Next)
			must(t, err)
			switch mode {
			case "stop_before_reservation":
				if row.Summary.State != "stopped" || run.State != ports.RunSettled {
					t.Fatal("STOP failed to settle", row.Summary.State, run.State)
				}
			case "not_issued":
				if row.Summary.State != "blocked" || run.State != ports.RunSettled || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrLaunchFailed {
					t.Fatal("negative launch lost", row.Summary.State, run.State)
				}
			default:
				if row.Summary.State != "blocked" || row.Summary.Blocker == nil || *row.Summary.Blocker != ports.ErrExecutionUnknown {
					t.Fatal("unknown launch was released", row.Summary.State)
				}
			}
			after, err := f.SuccessorBudgets().ReadBudget(ctx, loc)
			must(t, err)
			if after.Version != before.Version || after.Cursor != before.Cursor || after.Open != 0 || after.Approved != before.Approved || after.Pending != before.Pending {
				t.Fatal("unstarted run changed budget", before, after)
			}
		})
	}
}

func TestSuccessorPreparedExecutionIsFenced(t *testing.T) {
	f, wait, launch := preparedSuccessorLaunch(t)
	ctx, who := f.ctx, launch.Launcher
	head := wait.Preparation.Admission.Head
	row := f.current(t)
	state := ports.ErrorCode("WORKER_BLOCKED")
	must(t, f.ReserveRunLaunch(ctx, launch))
	claim := ports.RunClaim{TaskID: fixtureTask, RunID: r2Next, Identity: who, LaunchToken: launch.Token}
	must(t, f.MarkRunStarted(ctx, claim))
	gate := runtime.Launcher{Rows: f.Local, Runs: f.Local}
	must(t, gate.ConfirmPreparation(ctx, fixtureTask, r2Next, who, wait.Preparation.Admission))
	registered, err := f.Run(ctx, r2Next)
	must(t, err)
	if registered.Launch == nil || registered.Launch.Claimed || registered.Preparation.RetryAuthority == nil {
		t.Fatal("executor did not have a receipt before release")
	}
	f.run, err = f.ClaimRun(ctx, claim)
	must(t, err)
	f.run.Binding.Attempt = 1
	b := f.run.Binding
	if f.run.Preparation == nil || f.run.Preparation.RetryAuthority == nil || f.run.Preparation.RetryPending {
		t.Fatal("missing activation")
	}
	prepared := *f.run.Preparation.RetryAuthority
	// Lose the execution-side preparation after the owner was installed.
	// A running native row must not fall back to an unmetered dispatch.
	var original string
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `DELETE FROM budget_delivery WHERE local_task=? AND run_id=?
			AND json_extract(request,'$.Step')='prepare' RETURNING request`, b.Task.ID, b.RunID).Scan(&original)
	}))
	if _, err = f.FreezeInputs(ctx, b); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("lost preparation did not fence execution: %v", err)
	}
	retry, err := record.Decode[ports.BudgetEvent](original)
	must(t, err)
	must(t, f.write(ctx, func(tx *sql.Tx) error {
		decision, err := f.ApplyLocalBudgetEvidence(ctx, tx, retry)
		if err == nil && (decision.Cursor != prepared.Cursor || decision.Version != prepared.Version) {
			t.Fatal("recovered preparation advanced the ledger")
		}
		return err
	}))
	input, err := f.FreezeInputs(ctx, b)
	must(t, err)
	hash := successor.Digest("criteria")
	request := ports.DispatchIntent{Run: b, Inputs: input, SpecSHA: row.Spec.Digest, CriteriaSHA: hash, ContractViewSHA: hash, PromptSHA: hash}
	first, err := f.OpenDispatch(ctx, request)
	must(t, err)
	must(t, f.ResolveDispatch(ctx, first, ports.EffectNotIssued, nil))
	b.Attempt++
	request.Run = b
	intent, err := f.OpenDispatch(ctx, request)
	must(t, err)
	budget, err := f.SuccessorBudgets().ReadBudget(ctx, head.Location)
	must(t, err)
	if budget.Execution.Reserved != 1 || budget.Execution.Used != 0 || budget.Open != 1 {
		t.Fatal(budget)
	}
	session := runtime.ExecutionBudget{Run: prepared.Run, Ledger: f.SuccessorBudgets(), Journal: f.Local}
	w, err := f.IssueBudgetEffect(ctx, b, prepared.Run, ports.BudgetWorker, intent.Ref.ID)
	must(t, err)
	n := 0
	for range 2 {
		ok, err := session.Claim(ctx, b, w)
		must(t, err)
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("admitted %d worker calls", n)
	}
	// Both intents and the negative receipt are native rows in the same
	// run. A late copy of the first result cannot release the second action.
	for _, status := range []ports.WorkerStatus{"", ports.WorkerCompleted, ports.WorkerFailed} {
		err = f.write(ctx, func(tx *sql.Tx) error {
			kind := "worker_finished"
			result := ports.BudgetResult{Effect: ports.EffectApplied, Worker: status}
			doc := map[string]any{"attempt": first.Run.Attempt, "dispatch_id": first.Ref.ID, "status": status, "reported": true}
			if status == "" {
				kind, result.Effect = "worker_dispatch_resolved", ports.EffectNotIssued
				doc["state"] = result.Effect
			}
			ref, err := f.nativeEvent(ctx, tx, b.Task.ID, &b.RunID, kind, doc)
			if err != nil {
				return err
			}
			result.Receipt = ref.ID
			_, err = f.ApplyLocalBudgetEvidence(ctx, tx, ports.BudgetEvent{Run: prepared.Run, Step: ports.BudgetSettle,
				Receipt: ref.ID, Permit: w.Event.Permit, Result: &result})
			return err
		})
		if !record.Is(err, ports.ErrBindingChanged) {
			t.Fatalf("first dispatch used second permit for %q: %v", status, err)
		}
	}
	must(t, f.ResolveDispatch(ctx, intent, ports.EffectApplied, nil))
	progress := func(kind string, fields map[string]any) {
		fields["dispatch_id"], fields["attempt"] = intent.Ref.ID, b.Attempt
		doc, err := record.JSON(fields)
		must(t, err)
		must(t, f.SaveProgress(ctx, ports.RunProgress{Run: b, Event: &ports.Event{Kind: kind, Detail: record.Document(doc)}}))
	}
	progress("worker_finished", map[string]any{"status": ports.WorkerFailed, "reported": true})
	if v, err := f.SuccessorBudgets().ReadBudget(ctx, head.Location); err != nil || v.Execution.Used != 0 || v.Open != 1 {
		t.Fatalf("missing retry branch charged %+v %v", v, err)
	}
	progress("worker_failure_counted", map[string]any{"execution_failures": 1})
	if v, err := f.SuccessorBudgets().ReadBudget(ctx, head.Location); err != nil || v.Execution.Used != 1 || v.Open != 0 || v.Execution.Reserved != 0 {
		t.Fatalf("branch %+v %v", v, err)
	}
	if ok, err := session.Claim(ctx, b, w); err != nil || ok {
		t.Fatal("claimed stale effect")
	}
	row = f.current(t)
	_, err = f.SettleRun(ctx, ports.RunOutcome{Run: b, State: "blocked", Reason: &state, ExpectedRevision: row.Revision, Stage: []byte(`{"stage_id":"implement","turn":1,"execution_failures":1}`)})
	must(t, err)
	var open, unconfirmed int
	must(t, f.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM budget_action WHERE phase<>'settled'),(SELECT count(*) FROM budget_delivery WHERE decision IS NULL)").Scan(&open, &unconfirmed)
	}))
	if open+unconfirmed != 0 {
		t.Fatal(open, unconfirmed)
	}
}
