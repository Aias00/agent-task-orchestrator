// Package successor runs identical execution witnesses against two independent
// connections to the real authority. The provider is a deterministic fake.
package successor

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
)

func Digest(value string) ports.SHA256 { return contract.SHA256([]byte(value)) }
func Product(label string) ports.ProductID {
	return ports.ProductID("product-" + string(Digest(label)))
}
func Source(id ports.TaskID, site ports.ExecutionSite) ports.BudgetHead {
	return ports.BudgetHead{Location: ports.ExecutionLocation{Key: ports.ExecutionKey{Task: id}, Site: site, Local: id}, Fence: 1, Contract: Digest("contract")}
}

func History(t *testing.T, h ports.BudgetHead, policy ports.BudgetPolicy) ports.BudgetHistory {
	t.Helper()
	limits, err := task.EvidenceDigest("budget_policy/v1", policy)
	if err != nil {
		t.Fatal(err)
	}
	run := ports.BudgetRun{Head: h, Run: "source", Owner: "fixture", OwnerEpoch: 1, Kind: ports.RunInitial}
	prep := ports.BudgetEvent{Run: run, Step: ports.BudgetPrepare, Receipt: 1, Evidence: Digest("preparation")}
	history := ports.BudgetHistory{Source: h, Policy: policy, Runs: []ports.BudgetRunHistory{
		{Run: run.Run, Prepared: 1, Settled: 2, Spec: h.Contract, Limits: limits, Stage: Digest("stage"), Receipts: Digest("verified-empty"),
			Events: []ports.BudgetEvent{prep}},
	}}
	history.Digest, err = task.EvidenceDigest("budget_history/v1", []any{history.Source, policy, history.Runs})
	if err != nil {
		t.Fatal(err)
	}
	return history
}

type ledger struct {
	*testing.T
	ctx      context.Context
	one, two ports.BudgetAuthority
	run      ports.BudgetRun
	policy   ports.BudgetPolicy
	seq      ports.EventID
}

func start(t *testing.T, ctx context.Context, first, second ports.BudgetAuthority, h ports.BudgetHead, p ports.BudgetPolicy) *ledger {
	t.Helper()
	source := History(t, h, p)
	s, err := first.SeedBudget(ctx, source)
	if err != nil || s.Open != 0 || s.Version != 1 || s.Review.Used != 0 || s.Execution.Used != 0 || s.Verification.Used != 0 {
		t.Fatalf("seed %+v %v", s, err)
	}
	again, err := second.SeedBudget(ctx, source)
	if err != nil || again.Cursor != s.Cursor {
		t.Fatalf("seed replay %+v %v", again, err)
	}
	f := &ledger{T: t, ctx: ctx, one: first, two: second, run: source.Runs[0].Events[0].Run, policy: p, seq: 2}
	f.reject(f.reserve(ports.BudgetWorker, 1))
	f.prepare("active")
	return f
}

func (f *ledger) event(step ports.BudgetStep) ports.BudgetEvent {
	f.seq++
	e := ports.BudgetEvent{Run: f.run, Step: step, Receipt: f.seq, Evidence: Digest(fmt.Sprint(f.seq))}
	if step == ports.BudgetPrepare {
		e.ExpectedCursor = f.read().Cursor
	}
	return e
}

func (f *ledger) apply(e ports.BudgetEvent) ports.BudgetDecision {
	f.Helper()
	d, err := f.one.ApplyBudgetEvent(f.ctx, e)
	if err != nil {
		f.Fatalf("%s run %s event %d: %v", e.Step, e.Run.Run, e.Receipt, err)
	}
	replay, err := f.two.ApplyBudgetEvent(f.ctx, e)
	if err != nil || replay.Cursor != d.Cursor || replay.Version != d.Version || replay.Permit != d.Permit || replay.Phase != d.Phase {
		f.Fatalf("non-repeatable %s receipt %+v %+v %v", e.Step, d, replay, err)
	}
	return d
}

func (f *ledger) reject(e ports.BudgetEvent) {
	f.Helper()
	before := f.read()
	if _, err := f.one.ApplyBudgetEvent(f.ctx, e); err == nil {
		f.Fatalf("unexpected success %+v", e)
	}
	if after := f.read(); after.Cursor != before.Cursor || after.Version != before.Version {
		f.Fatal("partial authority mutation")
	}
}

func (f *ledger) read() ports.BudgetSnapshot {
	f.Helper()
	out, err := f.two.ReadBudget(f.ctx, f.run.Head.Location)
	if err != nil {
		f.Fatal(err)
	}
	for _, w := range []ports.BudgetWindow{out.Execution, out.Verification, out.Review} {
		if w.Used < 0 || w.Reserved < 0 || w.Limit < w.Used+w.Reserved {
			f.Fatalf("overdraw %+v", out)
		}
	}
	return out
}

func (f *ledger) prepare(id ports.RunID) ports.BudgetDecision {
	f.Helper()
	f.run.Run = id
	f.run.OwnerEpoch++
	f.run.Kind = ports.RunResume
	return f.apply(f.event(ports.BudgetPrepare))
}

func (f *ledger) move(next ports.BudgetHead) ports.BudgetDecision {
	f.Helper()
	f.run = ports.BudgetRun{Head: f.run.Head}
	e := f.event(ports.BudgetAdvance)
	e.Next = &next
	e.NextReviewer = f.policy.Reviewer
	d := f.apply(e)
	f.run = ports.BudgetRun{Head: next, Run: "initial", Owner: "new-worker", OwnerEpoch: 1, Kind: ports.RunInitial}
	return d
}

func (f *ledger) next(id ports.TaskID) ports.BudgetHead {
	loc := f.run.Head.Location
	if loc.Key.Parent == "" {
		loc.Key.Task = id
		loc.Local = id
	} else {
		loc.Key.Generation++
	}
	return ports.BudgetHead{Location: loc, Contract: f.run.Head.Contract, Fence: f.run.Head.Fence + 1}
}

func (f *ledger) reserve(stage ports.BudgetStage, attempt ports.Attempt) ports.BudgetEvent {
	e := f.event(ports.BudgetReserve)
	e.Action = ports.BudgetAction{Stage: stage, Attempt: attempt, Input: Digest("input"), Intent: e.Receipt, Payload: e.Evidence}
	if stage != ports.BudgetWorker {
		e.Action.Product = Product("work")
	}
	if stage == ports.BudgetReview || stage == ports.BudgetReviewCall {
		e.Action.Round = int(attempt)
		e.Action.Config = f.policy.Reviewer
	}
	return e
}

func (f *ledger) phase(step ports.BudgetStep, permit ports.SHA256) ports.BudgetEvent {
	e := f.event(step)
	e.Permit = permit
	return e
}

func (f *ledger) issue(e ports.BudgetEvent) ports.BudgetDecision {
	f.Helper()
	d := f.apply(e)
	return f.apply(f.phase(ports.BudgetIssue, d.Permit))
}

func (f *ledger) outcome(permit ports.SHA256, r ports.BudgetResult) ports.BudgetEvent {
	e := f.phase(ports.BudgetSettle, permit)
	if r.Effect == "" {
		r.Effect = ports.EffectApplied
	}
	r.Receipt, r.Evidence = e.Receipt, e.Evidence
	e.Result = &r
	return e
}

func (f *ledger) dispatch(e ports.BudgetEvent, r ports.BudgetResult) ports.BudgetDecision {
	f.Helper()
	d := f.issue(e)
	return f.apply(f.outcome(d.Permit, r))
}

func checkIssue(id string) ports.VerificationIssue {
	return ports.VerificationIssue{VerificationIssueKey: ports.VerificationIssueKey{Criterion: id, Fingerprint: Digest("same-fingerprint")}, Attribution: ports.VerificationImplementation}
}

func failures(issues ...ports.VerificationIssue) ports.BudgetResult {
	return ports.BudgetResult{Checks: &ports.BudgetCheckResult{RepairEligible: true, Issues: issues}}
}

func (f *ledger) round(attempt ports.Attempt, verdict string, retry bool) ports.BudgetDecision {
	f.Helper()
	round := f.reserve(ports.BudgetReview, attempt)
	d := f.issue(round)
	if !f.run.VerificationOnly && d.Review.Reserved != 1 {
		f.Fatalf("round not held %+v", d)
	}
	members := f.policy.Members
	if len(members) == 0 {
		members = []string{""}
	}
	phases := []ports.ReviewPhase{ports.ReviewInitial}
	if f.policy.CrossReview {
		phases = append(phases, ports.ReviewResponse)
	}
	var last ports.SHA256
	for _, phase := range phases {
		for _, member := range members {
			for n := 1; ; n++ {
				call := f.reserve(ports.BudgetReviewCall, attempt)
				a := &call.Action
				a.Member, a.Phase, a.FormatAttempt, a.RoundPermit, a.Previous = member, phase, n, d.Permit, last
				response := "valid"
				if retry && n == 1 {
					response = "INVALID_PROTOCOL"
				}
				c := f.issue(call)
				if c.Permit == d.Permit || c.Review.Reserved != d.Review.Reserved {
					f.Fatal("member borrowed round slot")
				}
				outcome := f.outcome(c.Permit, ports.BudgetResult{CallStatus: response})
				last = outcome.Evidence
				f.apply(outcome)
				if response == "valid" {
					break
				}
			}
		}
	}
	return f.apply(f.outcome(d.Permit, ports.BudgetResult{Verdict: verdict, ReviewID: int64(f.seq + 1)}))
}

func (f *ledger) compete(events []ports.BudgetEvent) ports.BudgetDecision {
	f.Helper()
	fence := make(chan struct{})
	decisions := make([]ports.BudgetDecision, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, authority := range []ports.BudgetAuthority{f.one, f.two} {
		wg.Go(func() {
			<-fence
			decisions[i], errs[i] = authority.ApplyBudgetEvent(f.ctx, events[i])
		})
	}
	close(fence)
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		f.Fatalf("race produced %v", errs)
	}
	for i, err := range errs {
		if err == nil {
			return decisions[i]
		}
	}
	f.Fatal("race granted no permit")
	return ports.BudgetDecision{}
}

// Exercise uses the same production transaction boundary for both engines.
func Exercise(t *testing.T, ctx context.Context, first, second ports.BudgetAuthority, base ports.ExecutionSite) {
	fixture := func(t *testing.T, name string, p ports.BudgetPolicy) *ledger {
		return start(t, ctx, first, second, Source(ports.TaskID(name), base), p)
	}
	policy := ports.BudgetPolicy{MaxAttempts: 3, ReviewLimit: 2, Reviewer: Digest("reviewer"), Verification: ports.VerificationFingerprintV1}
	t.Run("unknown_holds_admission_until_effect_proof", func(t *testing.T) {
		f := fixture(t, "inflight", policy)
		a := f.issue(f.reserve(ports.BudgetWorker, 1))
		b := f.apply(f.reserve(ports.BudgetWorker, 2))
		f.apply(f.phase(ports.BudgetUnknown, a.Permit))
		f.reject(f.reserve(ports.BudgetChecks, 3))
		f.reject(f.phase(ports.BudgetIssue, b.Permit))
		if current := f.read(); current.Uncertain != 1 || current.Execution.Reserved != 2 {
			t.Fatal(current)
		}
		f.apply(f.outcome(a.Permit, ports.BudgetResult{Worker: ports.WorkerCompleted}))
		d := f.apply(f.phase(ports.BudgetIssue, b.Permit))
		if d.Uncertain != 0 || d.Execution.Reserved != 1 || d.Execution.Used != 0 {
			t.Fatal(d)
		}
		f.apply(f.outcome(b.Permit, ports.BudgetResult{Worker: ports.WorkerFailed}))
		if ok, err := second.IssuedBudgetPermit(ctx, f.run, b.Permit); err != nil || ok {
			t.Fatal("settled permit revived")
		}
	})
	t.Run("attempts_runs_generations_and_unknown", func(t *testing.T) {
		f := fixture(t, "worker", policy)
		for i := 1; i <= 6; i++ {
			d := f.dispatch(f.reserve(ports.BudgetWorker, ports.Attempt(i)), ports.BudgetResult{Worker: ports.WorkerCompleted})
			if d.Execution.Used != 0 || d.Execution.Reserved != 0 {
				t.Fatal("successful dispatch was charged")
			}
		}
		failed := ports.BudgetResult{Worker: ports.WorkerFailed}
		f.dispatch(f.reserve(ports.BudgetWorker, 7), failed)
		f.prepare("run-2")
		f.dispatch(f.reserve(ports.BudgetWorker, 1), failed)
		orig := f.run
		s := f.move(f.next("worker-2"))
		if s.Execution.Used != 2 {
			t.Fatal(s.Execution)
		}
		f.apply(f.event(ports.BudgetPrepare))
		late := f.reserve(ports.BudgetWorker, 1)
		late.Run = orig
		f.reject(late)
		winner := f.compete([]ports.BudgetEvent{f.reserve(ports.BudgetWorker, 1), f.reserve(ports.BudgetWorker, 2)})
		f.apply(f.phase(ports.BudgetIssue, winner.Permit))
		d := f.apply(f.phase(ports.BudgetUnknown, winner.Permit))
		if d.Execution.Reserved != 1 || d.Execution.Used != 2 {
			t.Fatalf("lost last slot %+v", d.Execution)
		}
		f.reject(f.reserve(ports.BudgetWorker, 3))
		f.reject(f.outcome(winner.Permit, ports.BudgetResult{Effect: ports.EffectUnknown}))
		f.reject(f.event(ports.BudgetPrepare))
		settle := f.outcome(winner.Permit, failed)
		d = f.apply(settle)
		if d.Execution.Used != 3 || d.Execution.Reserved != 0 || d.Execution.Total != 3 {
			t.Fatal(d.Execution)
		}
		conflict := settle
		alt := *settle.Result
		alt.Worker = ports.WorkerCompleted
		conflict.Result = &alt
		f.reject(conflict)
		f.reject(f.reserve(ports.BudgetWorker, 4))
		f.move(f.next("worker-3"))
		if d = f.apply(f.event(ports.BudgetPrepare)); d.Execution.Used != 3 {
			t.Fatal(d.Execution)
		}
		f.reject(f.reserve(ports.BudgetWorker, 1))
	})
	t.Run("order_sensitive_check_settlement", func(t *testing.T) {
		for _, outcome := range []string{"pass", "fail", "unissued", "unknown", "fail-first"} {
			t.Run(outcome, func(t *testing.T) {
				f := fixture(t, "order-"+outcome, policy)
				a := f.issue(f.reserve(ports.BudgetChecks, 1))
				b := f.apply(f.reserve(ports.BudgetChecks, 2))
				if outcome != "unissued" {
					f.apply(f.phase(ports.BudgetIssue, b.Permit))
				}
				pass := ports.BudgetResult{Checks: &ports.BudgetCheckResult{Passed: true}}
				fail := failures(checkIssue("ordered"))
				first, last := pass, fail
				switch outcome {
				case "pass":
					last = pass
				case "fail-first":
					first, last = fail, pass
				case "unissued":
					last = ports.BudgetResult{Effect: ports.EffectNotIssued}
				}
				d := f.apply(f.outcome(a.Permit, first))
				if d.Open != 1 || d.Verification.Reserved != 1 {
					t.Fatal("risk lost", d)
				}
				if outcome == "unknown" {
					d = f.apply(f.phase(ports.BudgetUnknown, b.Permit))
					if d.Uncertain != 1 || d.Verification.Reserved != 1 {
						t.Fatal(d)
					}
					f.reject(f.event(ports.BudgetPrepare))
				}
				d = f.apply(f.outcome(b.Permit, last))
				charged := outcome != "pass" && outcome != "unissued"
				if d.Open != 0 || d.Uncertain != 0 || d.Verification.Reserved != 0 ||
					(d.Verification.Total == 1) != charged || (d.Verification.Used == 1) != (charged && outcome != "fail-first") {
					t.Fatal(d.Verification)
				}
				f.prepare("after")
				f.move(f.next(ports.TaskID("next-" + outcome)))
			})
		}
	})
	t.Run("preparation_cursor", func(t *testing.T) {
		f := fixture(t, "prep-order", policy)
		f.run.Run = "stale"
		f.run.OwnerEpoch++
		early := f.event(ports.BudgetPrepare)
		latest := f.prepare("new")
		f.reject(early)
		f.reject(f.reserve(ports.BudgetWorker, 0))
		prior := f.run
		f.apply(f.event(ports.BudgetClose))
		f.reject(f.reserve(ports.BudgetWorker, 1))
		if after := f.prepare("resumed"); after.Execution != latest.Execution {
			t.Fatal("preparation spent a unit")
		}
		a := f.reserve(ports.BudgetWorker, 1)
		a.Run = prior
		f.reject(a)
	})
	t.Run("repair_is_specific_and_rebindable", func(t *testing.T) {
		f := fixture(t, "bound-repair", policy)
		base := f.dispatch(f.reserve(ports.BudgetChecks, 1), failures(checkIssue("repair")))
		start := f.reserve(ports.BudgetWorker, 2)
		f.reject(start)
		start.Action.RepairPermit, start.Action.RepairReceipt, start.Action.RepairProduct = base.RepairPermit, f.seq-1, Product("work")
		wrong := start
		wrong.Action.RepairProduct = Product("other")
		f.reject(wrong)
		key := f.apply(start)
		f.apply(f.phase(ports.BudgetUnknown, key.Permit))
		again := f.reserve(ports.BudgetWorker, 3)
		again.Action.RepairPermit, again.Action.RepairReceipt, again.Action.RepairProduct = start.Action.RepairPermit, start.Action.RepairReceipt, start.Action.RepairProduct
		f.reject(again)
		f.apply(f.outcome(key.Permit, ports.BudgetResult{Effect: ports.EffectNotIssued}))
		f.dispatch(again, ports.BudgetResult{Worker: ports.WorkerCompleted})
		if allowed, err := first.IssuedBudgetPermit(ctx, f.run, key.Permit); err != nil || allowed {
			t.Fatal("revoked effect still executable", err)
		}
		u, err := first.BudgetIssueUsage(ctx, f.run.Head.Location, checkIssue("repair").VerificationIssueKey)
		if err != nil || u.AutoReworks != 1 {
			t.Fatalf("rebinding charged another repair %+v %v", u, err)
		}
	})
	t.Run("checks", func(t *testing.T) {
		p := policy
		p.MaxAttempts = 4
		f := fixture(t, "checks", p)
		i := checkIssue("F")
		empty, err := second.BudgetIssueUsage(ctx, f.run.Head.Location, i.VerificationIssueKey)
		if err != nil || empty.Event != 0 || empty.AutoReworks != 0 || empty.EnvironmentRechecks != 0 {
			t.Fatalf("new fingerprint should have no prior usage: %+v %v", empty, err)
		}
		d := f.dispatch(f.reserve(ports.BudgetChecks, 1), failures(i, i))
		if d.Verification.Used != 1 || len(d.Issues) != 1 || d.Issues[0].AutoReworks != 1 || d.RepairPermit == "" {
			t.Fatalf("first batch %+v", d)
		}
		repair := d.RepairPermit
		f.move(f.next("check-again"))
		f.apply(f.event(ports.BudgetPrepare))
		other := checkIssue("G")
		d = f.dispatch(f.reserve(ports.BudgetChecks, 1), failures(i, other))
		if d.Action != "controller_review" || d.RepairPermit != "" || d.Verification.Used != 2 {
			t.Fatalf("consumed issue %+v", d)
		}
		usage, err := first.BudgetIssueUsage(ctx, f.run.Head.Location, other.VerificationIssueKey)
		if err != nil || usage.AutoReworks != 0 {
			t.Fatalf("partial repair %+v %v", usage, err)
		}
		d = f.dispatch(f.reserve(ports.BudgetChecks, 2), failures(other))
		if d.RepairPermit == "" || d.Verification.Used != 3 {
			t.Fatalf("different criterion %+v", d)
		}
		act := f.reserve(ports.BudgetWorker, 3)
		act.Action.RepairPermit, act.Action.RepairProduct, act.Action.RepairReceipt = repair, Product("work"), f.seq-1
		f.reject(act)
		act.Action.RepairPermit = d.RepairPermit
		f.dispatch(act, ports.BudgetResult{Worker: ports.WorkerCompleted})
		alt := f.reserve(ports.BudgetWorker, 4)
		alt.Action.RepairPermit = repair
		f.reject(alt)
		d = f.dispatch(f.reserve(ports.BudgetChecks, 5), ports.BudgetResult{Checks: &ports.BudgetCheckResult{Passed: true}})
		if d.Verification.Used != 0 || d.Verification.Total != 3 {
			t.Fatal(d.Verification)
		}
		f.prepare("run-3")
		unknown := checkIssue("Z")
		unknown.Attribution = ports.VerificationUnknown
		d = f.dispatch(f.reserve(ports.BudgetChecks, 1), failures(unknown))
		if d.Verification.Used != 1 || d.Reason != "diagnosis_required" {
			t.Fatal(d)
		}
		host := checkIssue("H")
		host.Attribution = ports.VerificationHostEnvironment
		d = f.dispatch(f.reserve(ports.BudgetChecks, 2), failures(i, host))
		if d.Verification.Used != 1 || d.Action != "host_recheck" || d.RepairPermit != "" {
			t.Fatal(d)
		}
		code := ports.ErrorCode("CHECK_BATCH_ERROR")
		d = f.dispatch(f.reserve(ports.BudgetChecks, 3), ports.BudgetResult{Checks: &ports.BudgetCheckResult{Failure: &code}})
		if d.Verification.Used != 1 || d.RepairPermit != "" {
			t.Fatal(d)
		}
	})
	t.Run("observe", func(t *testing.T) {
		p := policy
		p.Verification = ports.VerificationObserveV1
		f := fixture(t, "observe", p)
		i := checkIssue("same")
		for n := 1; n <= 2; n++ {
			d := f.dispatch(f.reserve(ports.BudgetChecks, ports.Attempt(n)), failures(i))
			if d.Issues[0].AutoReworks != n || d.RepairPermit == "" {
				t.Fatalf("observe cap %+v", d)
			}
		}
		f.run.VerificationOnly = true
		f.prepare("observe-again")
		d := f.dispatch(f.reserve(ports.BudgetChecks, 1), failures(i))
		if d.RepairPermit != "" || d.Verification.Used != 2 || d.Verification.Total != 3 {
			t.Fatal(d)
		}
		d = f.round(1, "request_changes", false)
		if d.Review.Used != 0 || d.Review.Reserved != 0 {
			t.Fatal(d)
		}
	})
	t.Run("same_receipt_and_last_check", func(t *testing.T) {
		for n := range 2 {
			p := policy
			p.MaxAttempts = 1
			f := fixture(t, fmt.Sprintf("last-verification-%d", n), p)
			lhs, rhs := first, second
			if n == 1 {
				lhs, rhs = rhs, lhs
			}
			proposals := [2]ports.BudgetEvent{f.reserve(ports.BudgetChecks, 1), f.reserve(ports.BudgetChecks, 2)}
			conflict := proposals[n]
			conflict.Action.Input = Digest("other input")
			commit := make(chan struct{})
			locked := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- lhs.(budget.BudgetLedger).Run(ctx, true, func(q budget.BudgetQuery) error {
					if _, err := q.ApplyBudgetEvent(proposals[n]); err != nil {
						close(locked)
						return err
					}
					close(locked)
					<-commit
					return nil
				})
			}()
			<-locked
			type answer struct {
				d   ports.BudgetDecision
				err error
			}
			answers := make(chan answer, 3)
			for _, e := range []ports.BudgetEvent{proposals[1-n], proposals[n], conflict} {
				go func() {
					d, err := rhs.ApplyBudgetEvent(ctx, e)
					answers <- answer{d, err}
				}()
			}
			close(commit)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			winner := f.apply(proposals[n])
			accepted := 0
			for range 3 {
				r := <-answers
				if r.err == nil {
					accepted++
					if r.d.Permit != winner.Permit || r.d.Cursor != winner.Cursor || r.d.Version != winner.Version {
						t.Fatal("changed receipt")
					}
				}
			}
			if accepted != 1 || f.read().Verification.Reserved != 1 {
				t.Fatal("invalid contention", accepted)
			}
			f.apply(f.phase(ports.BudgetIssue, winner.Permit))
			d := f.apply(f.outcome(winner.Permit, failures(checkIssue("last"))))
			if d.Verification.Used != 1 || d.Open != 0 || d.RepairPermit != "" {
				t.Fatal(d)
			}
		}
	})
	t.Run("grant_chain", func(t *testing.T) {
		f := fixture(t, "review", policy)
		f.round(1, "request_changes", true)
		d := f.round(2, "request_changes", true)
		verdict := f.seq
		if d.Review.Used != 2 || d.Review.Reserved != 0 || d.Open != 0 {
			t.Fatal(d)
		}
		f.reject(f.reserve(ports.BudgetReview, 3))
		e := f.event(ports.BudgetApprove)
		e.Grant = &ports.BudgetApproval{Question: "question", Kind: ports.ReviewBudgetQuestion, Answer: "3", Actor: "operator", Product: Product("work"),
			AnswerEvent: e.Receipt, LastVerdict: verdict, Evidence: e.Evidence}
		d = f.apply(e)
		if d.Pending != 3 || d.Review.Limit != 2 {
			t.Fatal(d)
		}
		tampered := f.event(ports.BudgetAdvance)
		tampered.Run = ports.BudgetRun{Head: f.run.Head}
		attempt := f.next("review-2")
		tampered.Next = &attempt
		tampered.NextReviewer = Digest("replacement")
		f.reject(tampered)
		f.move(f.next("review-2"))
		d = f.apply(f.event(ports.BudgetPrepare))
		if d.GrantApplied != "question" || d.Approved != 3 || d.Review.Limit != 5 || d.Review.Used != 2 {
			t.Fatal(d)
		}
		d = f.prepare("second")
		if d.GrantApplied != "" || d.Review.Limit != 5 || d.Review.Used != 2 {
			t.Fatal(d)
		}
		d = f.round(1, "request_changes", true)
		if d.Review.Limit-d.Review.Used != 2 || d.Approved != 3 {
			t.Fatal(d)
		}
		f.move(f.next("review-3"))
		d = f.apply(f.event(ports.BudgetPrepare))
		if d.Review.Used != 3 || d.Approved != 3 || d.Review.Limit != 5 {
			t.Fatal(d)
		}
	})
	t.Run("round_competition", func(t *testing.T) {
		p := policy
		p.ReviewLimit = 1
		p.Members = []string{"R", "S"}
		p.CrossReview = true
		f := fixture(t, "panel", p)
		winner := f.compete([]ports.BudgetEvent{f.reserve(ports.BudgetReview, 1), f.reserve(ports.BudgetReview, 2)})
		f.apply(f.outcome(winner.Permit, ports.BudgetResult{Effect: ports.EffectNotIssued}))
		d := f.round(3, "request_changes", true)
		if d.Open != 0 || d.Review.Used != 1 || d.Review.Reserved != 0 || d.Review.Total != 1 {
			t.Fatal(d)
		}
	})
	t.Run("review_format_boundary_and_late_child", func(t *testing.T) {
		for _, adapter := range []string{"ordinary", "single_format"} {
			p := policy
			cap := 3
			if adapter == "single_format" {
				p.SingleFormat = []string{""}
				cap = 1
			}
			f := fixture(t, adapter+"-format", p)
			round := f.issue(f.reserve(ports.BudgetReview, 1))
			var previous ports.SHA256
			next := func(n int) ports.BudgetEvent {
				e := f.reserve(ports.BudgetReviewCall, 1)
				e.Action.RoundPermit, e.Action.FormatAttempt, e.Action.Phase, e.Action.Previous = round.Permit, n, ports.ReviewInitial, previous
				return e
			}
			for i := 1; i <= cap; i++ {
				call := f.issue(next(i))
				failure := f.outcome(call.Permit, ports.BudgetResult{CallStatus: "INVALID_PROTOCOL"})
				previous = failure.Evidence
				f.apply(failure)
			}
			f.reject(next(cap + 1))
			d := f.apply(f.outcome(round.Permit, ports.BudgetResult{Effect: ports.EffectRejected}))
			if d.Open != 0 || d.Review.Used != 0 || d.Review.Reserved != 0 {
				t.Fatal(d)
			}
		}
		p := policy
		p.Members = []string{"A", "B"}
		f := fixture(t, "panel-late", p)
		round := f.issue(f.reserve(ports.BudgetReview, 1))
		e := f.reserve(ports.BudgetReviewCall, 1)
		e.Action.Member, e.Action.Phase, e.Action.FormatAttempt, e.Action.RoundPermit = "A", ports.ReviewInitial, 1, round.Permit
		call := f.issue(e)
		f.apply(f.phase(ports.BudgetUnknown, call.Permit))
		d := f.apply(f.phase(ports.BudgetUnknown, round.Permit))
		if d.Open != 2 || d.Uncertain != 2 || d.Review.Reserved != 1 {
			t.Fatal(d)
		}
		f.reject(f.outcome(round.Permit, ports.BudgetResult{Effect: ports.EffectRejected}))
		late := f.outcome(call.Permit, ports.BudgetResult{CallStatus: "valid"})
		d = f.apply(late)
		if d.Uncertain != 1 || d.Open != 1 || d.Review.Reserved != 1 {
			t.Fatal(d)
		}
		more := f.reserve(ports.BudgetReviewCall, 1)
		more.Action.Member, more.Action.Phase, more.Action.FormatAttempt, more.Action.RoundPermit, more.Action.Previous = "B", ports.ReviewInitial, 1, round.Permit, late.Evidence
		f.reject(more)
		d = f.apply(f.outcome(round.Permit, ports.BudgetResult{Effect: ports.EffectRejected}))
		if d.Open != 0 || d.Uncertain != 0 || d.Review.Reserved != 0 || d.Review.Used != 0 {
			t.Fatal(d)
		}
		f.reject(more)
	})
	t.Run("concurrent_issue", func(t *testing.T) {
		p := policy
		p.MaxAttempts = 4
		f := fixture(t, "fingerprint", p)
		actions := []ports.SHA256{f.issue(f.reserve(ports.BudgetChecks, 1)).Permit, f.issue(f.reserve(ports.BudgetChecks, 2)).Permit}
		i := checkIssue("F")
		outcomes := []ports.BudgetEvent{f.outcome(actions[0], failures(i)), f.outcome(actions[1], failures(i))}
		var wg sync.WaitGroup
		var receipts [2]ports.BudgetDecision
		var errs [2]error
		barrier := make(chan struct{})
		for n, store := range []ports.BudgetAuthority{first, second} {
			wg.Go(func() { <-barrier; receipts[n], errs[n] = store.ApplyBudgetEvent(ctx, outcomes[n]) })
		}
		close(barrier)
		wg.Wait()
		grants := 0
		for n, d := range receipts {
			if errs[n] != nil {
				t.Fatal(errs[n])
			}
			if d.RepairPermit != "" {
				grants++
			}
			if f.apply(outcomes[n]).RepairPermit != d.RepairPermit {
				t.Fatal("receipt changed")
			}
		}
		if s := f.read(); s.Verification.Used != 2 || grants != 1 {
			t.Fatalf("group %+v grants %d", s, grants)
		}
	})
}

// ExerciseMembers runs on the workflow authority. The siblings deliberately
// have identical event, attempt, run, issue and question namespaces at origin.
func ExerciseMembers(t *testing.T, ctx context.Context, first, second ports.BudgetAuthority, site ports.ExecutionSite) {
	policy := ports.BudgetPolicy{MaxAttempts: 3, Verification: ports.VerificationFingerprintV1}
	member := func(parent ports.TaskID, name string, id ports.TaskID, site ports.ExecutionSite) *ledger {
		h := Source(id, site)
		h.Location.Key.Parent, h.Location.Key.Child = parent, name
		return start(t, ctx, first, second, h, policy)
	}
	sibling := site
	if site.Authority == ports.ClusterAuthority {
		sibling.Node.Instance = "second-witness"
		sibling.Instance = "second-execution"
	}
	a := member("workflow-a", "A", "task-a", site)
	b := member("workflow-a", "B", "task-b", sibling)
	c := member("workflow-b", "A", "task-c", site)
	sa, sb, sc := a.read(), b.read(), c.read()
	if sa.Group == sb.Group || sa.Group == sc.Group || sc.Group == sb.Group {
		t.Fatal("sibling collision")
	}
	i := checkIssue("same")
	if a.dispatch(a.reserve(ports.BudgetChecks, 1), failures(i)).RepairPermit == "" {
		t.Fatal("no first grant")
	}
	if after := b.read(); after.Cursor != sb.Cursor || after.Verification.Used != 0 {
		t.Fatal("sibling debit")
	}
	if c.dispatch(c.reserve(ports.BudgetChecks, 1), failures(i)).RepairPermit == "" ||
		b.dispatch(b.reserve(ports.BudgetChecks, 1), failures(i)).RepairPermit == "" {
		t.Fatal("issue usage escaped its node")
	}
	siblingBefore := b.read()
	old := a.run
	for generation := 1; generation <= 2; generation++ {
		next := a.next(ports.TaskID(fmt.Sprintf("generation-%d", generation)))
		if moved := a.move(next); moved.Group != sa.Group || moved.Head.Location.Key.Generation != ports.Generation(generation) {
			t.Fatal("bad member head")
		}
		a.apply(a.event(ports.BudgetPrepare))
		d := a.dispatch(a.reserve(ports.BudgetChecks, 1), failures(i))
		if d.RepairPermit != "" || d.Verification.Used != 1+generation {
			t.Fatalf("member inherited %+v", d)
		}
		if a.read().Group != sa.Group || b.read().Cursor != siblingBefore.Cursor {
			t.Fatal("sibling cursor changed")
		}
	}
	stale := a.reserve(ports.BudgetWorker, 3)
	stale.Run = old
	a.reject(stale)
	route := a.next("wrong")
	route.Location.Key.Child = "B"
	transfer := a.event(ports.BudgetAdvance)
	transfer.Run = ports.BudgetRun{Head: a.run.Head}
	transfer.Next = &route
	a.reject(transfer)
	forged := a.reserve(ports.BudgetChecks, 2)
	forged.Run.Head.Location.Site.Instance = "clone"
	a.reject(forged)
	orphan := History(t, a.run.Head, policy)
	if _, err := first.SeedBudget(ctx, orphan); err == nil {
		t.Fatal("second origin reset the member chain")
	}
}

// ExerciseReplay checks nonempty, multi-run source ingestion, rollback of a
// partial historical import, idempotent seeding, and the member/binding fence.
func ExerciseReplay(t *testing.T, ctx context.Context, store, peer ports.BudgetAuthority, site ports.ExecutionSite) {
	ctxRun := func(id ports.TaskID) ports.BudgetHistory {
		return History(t, Source(id, site), ports.BudgetPolicy{MaxAttempts: 3, Verification: ports.VerificationFingerprintV1})
	}
	source := ctxRun("with-history")
	key, err := task.BudgetGroupID(source.Source.Location)
	if err != nil {
		t.Fatal(err)
	}
	row := &source.Runs[0]
	row.Settled = 1000
	run := row.Events[0].Run
	for i := 0; i < 3; i++ {
		n := ports.EventID(2 + i*4)
		intent := ports.BudgetAction{Stage: ports.BudgetWorker, Attempt: ports.Attempt(i + 1), Payload: Digest(fmt.Sprint(n)), Input: Digest("prefix"), Intent: n}
		permit, err := task.BudgetPermit(key, run, intent)
		if err != nil {
			t.Fatal(err)
		}
		result := ports.BudgetResult{Effect: ports.EffectApplied, Receipt: n + 2, Evidence: Digest(fmt.Sprint(n + 2)), Worker: ports.WorkerFailed}
		if i == 1 {
			result.Worker = ports.WorkerCompleted
		}
		row.Events = append(row.Events, ports.BudgetEvent{Run: run, Step: ports.BudgetReserve, Action: intent, Receipt: n, Evidence: intent.Payload},
			ports.BudgetEvent{Run: run, Step: ports.BudgetIssue, Permit: permit, Receipt: n + 1, Evidence: Digest(fmt.Sprint(n + 1))},
			ports.BudgetEvent{Run: run, Step: ports.BudgetSettle, Permit: permit, Receipt: n + 2, Evidence: result.Evidence, Result: &result})
	}
	for n := 1; n <= 103; n++ {
		next := source.Runs[0]
		next.Prepared, next.Settled = 1000+ports.EventID(n*3), 1001+ports.EventID(n*3)
		next.Run = ports.RunID(fmt.Sprintf("resume-%d", n))
		msg := row.Events[0]
		msg.Run.Run, msg.Run.Kind, msg.Receipt = next.Run, ports.RunResume, next.Prepared
		msg.Evidence = Digest(string(next.Run))
		next.Events = []ports.BudgetEvent{msg}
		next.Stage = Digest("stage overwritten")
		next.Receipts = Digest(string(next.Run))
		source.Runs = append(source.Runs, next)
	}
	seal := func(h *ports.BudgetHistory) {
		h.Digest, err = task.EvidenceDigest("budget_history/v1", []any{h.Source, h.Policy, h.Runs})
		if err != nil {
			t.Fatal(err)
		}
	}
	firstRun := &source.Runs[0]
	for _, damage := range []func(*ports.BudgetRunHistory){
		func(r *ports.BudgetRunHistory) { r.Events = r.Events[:len(r.Events)-1] },
		func(r *ports.BudgetRunHistory) { r.Events[2].Evidence = "" },
		func(r *ports.BudgetRunHistory) { r.Events[2].Run.Owner = "other" },
		func(r *ports.BudgetRunHistory) { r.Settled = 0 },
		func(r *ports.BudgetRunHistory) { r.Receipts = "" },
		func(r *ports.BudgetRunHistory) { r.Events[3].Result = nil },
	} {
		before := *firstRun
		firstRun.Events = slices.Clone(before.Events)
		damage(firstRun)
		seal(&source)
		if _, err = store.SeedBudget(ctx, source); err == nil {
			t.Fatal("seeded unverifiable inventory")
		}
		if _, err = peer.ReadBudget(ctx, source.Source.Location); err == nil {
			t.Fatal("failed history left a group")
		}
		*firstRun = before
	}
	seal(&source)
	a, err := store.SeedBudget(ctx, source)
	if err != nil || a.Execution.Used != 2 || a.Execution.Total != 2 || a.Open != 0 || a.Version < 110 {
		t.Fatalf("seeded %+v %v", a, err)
	}
	b, err := peer.SeedBudget(ctx, source)
	if err != nil || a.Cursor != b.Cursor || a.Version != b.Version {
		t.Fatalf("seed replay %+v %v", b, err)
	}
	firstRun.Receipts = Digest("different inventory")
	seal(&source)
	if _, err = peer.SeedBudget(ctx, source); err == nil {
		t.Fatal("changed replay inventory accepted")
	}
	if after, err := store.ReadBudget(ctx, source.Source.Location); err != nil || after.Cursor != a.Cursor {
		t.Fatal("history changed after rejected import")
	}
}
