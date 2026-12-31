// Package node exercises a real execution journal and an independent authority.
package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

type openAuthority func(*testing.T) (ports.BudgetAuthority, func())

type memberCase struct {
	name          string
	parent        ports.TaskID
	withGrant     bool
	alreadyBound  bool
	stopOnPrepare bool
	stopBeforeAck ports.BudgetStage
}

type stopAfterPrepare struct {
	ports.BudgetAuthority
	stop func()
}

func (a stopAfterPrepare) ApplyBudgetEvent(ctx context.Context, event ports.BudgetEvent) (ports.BudgetDecision, error) {
	d, err := a.BudgetAuthority.ApplyBudgetEvent(ctx, event)
	if err == nil && event.Step == ports.BudgetPrepare {
		a.stop()
	}
	return d, err
}

func Exercise(t *testing.T, site ports.ExecutionSite, connect openAuthority) {
	for _, c := range []memberCase{
		{name: "stop_before_reserve_ack", parent: "task-00000000000000000000000000000046", stopBeforeAck: ports.BudgetWorker},
		{name: "stop_before_checks_ack", parent: "task-00000000000000000000000000000047", stopBeforeAck: ports.BudgetChecks},
		{name: "stop_before_review_ack", parent: "task-00000000000000000000000000000048", stopBeforeAck: ports.BudgetReviewCall},
		{name: "archived_reviewer", parent: "task-00000000000000000000000000000042"},
		{name: "archived_approval", parent: "task-00000000000000000000000000000044", withGrant: true},
		{name: "inherited_approval", parent: "task-00000000000000000000000000000043", withGrant: true, alreadyBound: true},
		{name: "stop_during_confirmation", parent: "task-00000000000000000000000000000045", withGrant: true, alreadyBound: true, stopOnPrepare: true},
	} {
		t.Run(c.name, func(t *testing.T) { exerciseMember(t, site, connect, c) })
	}
}

func exerciseMember(t *testing.T, site ports.ExecutionSite, connect openAuthority, c memberCase) {
	parent, withGrant := c.parent, c.withGrant
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "execution.db")
	process := platform.Inspector{}
	codec := contract.Codec{}
	must(sqlite.InitializeLocal(ctx, path))
	var node *sqlite.Local
	var ledger ports.BudgetAuthority
	var disconnect func()
	closeStores := func() {
		t.Helper()
		if disconnect != nil {
			disconnect()
			disconnect = nil
		}
		if node != nil {
			must(node.Close())
			node = nil
		}
	}
	t.Cleanup(closeStores)
	reopen := func() {
		t.Helper()
		closeStores()
		ledger, disconnect = connect(t)
		var err error
		node, err = sqlite.OpenLocal(ctx, path, codec, site.Instance, false, process)
		must(err)
	}
	reopen()
	raw, err := os.ReadFile("../../../../testdata/compat/core/spec-current.golden.json")
	must(err)
	specDoc, err := contract.ParseObject(raw, ports.ErrInvalidJSON)
	must(err)
	review := ports.JSONDocument(`{"agent":{"kind":"codex"},"max_review_rounds":2}`)
	effective, err := contract.NormalizeReviewerOverride(review)
	must(err)
	specDoc["reviewer"] = effective.Document
	raw, err = contract.Encode(specDoc)
	must(err)
	spec, err := contract.ReadFrozenTask(raw, contract.SHA256(raw), ports.Repository{}, "")
	must(err)
	gen := ports.Generation(0)
	id := record.StableTaskID(parent, "budget")
	target := ports.TaskBinding{ID: id, Kind: ports.ChildTask, ParentID: &parent, Generation: &gen, ChildName: "budget", Repository: spec.Repo}
	work := ports.Worktree{Task: target, Path: filepath.Join(dir, string(id)), Ref: "ato/" + string(id), Base: spec.Base}
	manifest, err := contract.Encode(map[string]any{"base_commit": spec.Base, "dependencies": []any{}})
	must(err)
	row, err := node.CreateChildTask(ctx, ports.TaskRecord{Summary: ports.TaskSummary{Task: target}, Spec: spec, Reviewer: spec.Reviewer, Worktree: &work, Origin: ports.SubmissionOrigin{Kind: "child_task"}},
		ports.IntegrationManifest{Base: spec.Base, Document: manifest, Digest: contract.SHA256(manifest)})
	must(err)
	loc, err := task.ExecutionLocation(target, site.Instance)
	must(err)
	loc.Site = site
	placed := target
	if site.Authority == ports.ClusterAuthority {
		placed.Node, placed.LocalTaskID = &site.Node, &id
	}
	head := ports.BudgetHead{Location: loc, Contract: spec.Digest, Fence: 1}
	processID, err := process.Identify(ctx, os.Getpid())
	must(err)
	reserveLaunch := func(run ports.RunID, kind ports.RunKind) (ports.LaunchIntent, ports.RunClaim) {
		t.Log("prepare", kind)
		prep := ports.RunPreparation{Task: target, RunID: run, Kind: kind, Frozen: spec, Worktree: &work, ExpectedRowRevision: row.Revision}
		r, err := node.PrepareRun(ctx, prep)
		must(err)
		token := successor.Digest(string(run))
		intent := ports.LaunchIntent{Run: r.Binding, Spec: spec.Digest, Token: token, Launcher: processID}
		must(node.ReserveRunLaunch(ctx, intent))
		return intent, ports.RunClaim{TaskID: id, RunID: run, Identity: processID, LaunchToken: token}
	}
	launch := func(run ports.RunID, kind ports.RunKind) ports.RunClaim {
		_, claim := reserveLaunch(run, kind)
		must(node.MarkRunStarted(ctx, claim))
		return claim
	}
	open := func(b ports.RunBinding) ports.DispatchIntent {
		t.Helper()
		inputs, err := node.FreezeInputs(ctx, b)
		must(err)
		digest := successor.Digest("criteria")
		action, err := node.OpenDispatch(ctx, ports.DispatchIntent{Run: b, Inputs: inputs, SpecSHA: spec.Digest, CriteriaSHA: digest, ContractViewSHA: digest, PromptSHA: digest})
		must(err)
		return action
	}
	progress := func(i ports.DispatchIntent, kind string, fields map[string]any) {
		t.Helper()
		fields["dispatch_id"], fields["attempt"] = i.Ref.ID, i.Run.Attempt
		doc, err := json.Marshal(fields)
		must(err)
		must(node.SaveProgress(ctx, ports.RunProgress{Run: i.Run, Event: &ports.Event{Kind: kind, Detail: doc}}))
	}
	finish := func(i ports.DispatchIntent, used int) {
		t.Helper()
		reason := ports.ErrorCode("WORKER_FAILED")
		row, err = node.Task(ctx, id)
		must(err)
		stage, err := json.Marshal(map[string]any{"stage_id": "implement", "turn": 1, "execution_failures": used})
		must(err)
		_, err = node.SettleRun(ctx, ports.RunOutcome{Run: i.Run, State: "blocked", Reason: &reason, ExpectedRevision: row.Revision, Stage: stage})
		must(err)
		row, err = node.Task(ctx, id)
		must(err)
	}
	checkLocation := func(g ports.Generation) sqlite.TakeoverRead {
		t.Helper()
		sealed, err := node.ReadPlacedTakeoverSource(ctx, placed, site)
		must(err)
		if sealed.Task.Summary.Task.ID != target.ID || sealed.Evidence.Location != loc || sealed.Evidence.Binding.Task != parent ||
			sealed.Evidence.Binding.Child != id || sealed.Evidence.Binding.Generation == nil || *sealed.Evidence.Binding.Generation != g {
			t.Fatal("source lost parent or placement")
		}
		wrong := placed
		wrong.ChildName = "sibling"
		if _, err = node.ReadPlacedTakeoverSource(ctx, wrong, site); err == nil {
			t.Fatal("sibling binding accepted")
		}
		wrong = placed
		expired := g + 1
		wrong.Generation = &expired
		if _, err = node.ReadPlacedTakeoverSource(ctx, wrong, site); err == nil {
			t.Fatal("wrong generation accepted")
		}
		moved := site
		moved.Instance = "other"
		if _, err = node.ReadPlacedTakeoverSource(ctx, placed, moved); err == nil {
			t.Fatal("placement drift accepted")
		}
		return sealed
	}
	rotate := func(g ports.Generation) {
		t.Helper()
		next := row
		target.Generation = &g
		placed.Generation = &g
		next.Summary.Task = target
		next.Spec, next.Reviewer = spec, spec.Reviewer
		key := record.StableTaskID(parent, "execution/budget/"+string(rune('0'+g)))
		work = ports.Worktree{Task: target, Path: filepath.Join(dir, string(key)), Ref: "ato/" + string(key), Base: spec.Base}
		next.Worktree = &work
		row, err = node.ReplaceChildGeneration(ctx, row, next, ports.IntegrationManifest{Base: spec.Base, Document: manifest, Digest: contract.SHA256(manifest)})
		must(err)
		loc.Key.Generation = g
		head.Location = loc
	}
	noLaunch := func(run ports.RunID) {
		t.Helper()
		intent, _ := reserveLaunch(run, ports.RunInitial)
		_, err = node.SettleRunLaunch(ctx, ports.LaunchSettlement{Intent: intent, State: ports.EffectNotIssued})
		must(err)
		row, err = node.Task(ctx, id)
		must(err)
	}
	noLaunch("run-00000000000000000000000000000049")
	checkLocation(0)
	rotate(1)
	first := launch("run-00000000000000000000000000000051", ports.RunInitial)
	run, err := node.ClaimRun(ctx, first)
	must(err)
	run.Binding.Task = target
	run.Binding.Attempt = 1
	intent := open(run.Binding)
	progress(intent, "worker_started", map[string]any{})
	must(node.ResolveDispatch(ctx, intent, ports.EffectApplied, nil))
	progress(intent, "worker_finished", map[string]any{"reported": true, "status": ports.WorkerFailed})
	progress(intent, "worker_failure_counted", map[string]any{"execution_failures": 1})
	rounds := 1
	if withGrant {
		rounds = 2
	}
	config := row.Reviewer.Digest
	for round := 1; round <= rounds; round++ {
		intent.Run.Attempt++
		retry := open(intent.Run)
		progress(retry, "worker_started", map[string]any{})
		must(node.ResolveDispatch(ctx, retry, ports.EffectApplied, nil))
		progress(retry, "worker_finished", map[string]any{"reported": true, "status": ports.WorkerCompleted})
		product := successor.Product("native-review-" + strconv.Itoa(round))
		// A generation change also changes the frozen spec digest in the
		// check binding. Its dispatch, result and proof must use the old spec.
		check, err := node.OpenCheckDispatch(ctx, ports.CheckRequest{Binding: retry.Run, Worktree: work,
			Snapshot: &product, Inputs: retry.Inputs, Criteria: spec.Contract.Acceptance})
		must(err)
		bind := ports.ProofBinding{TaskID: id, RunID: &retry.Run.RunID, Attempt: &retry.Run.Attempt, ProductID: &product,
			Base: &spec.Base, Input: &retry.Inputs, Generation: retry.Run.Task.Generation}
		batch := ports.CheckSet{Run: retry.Run, Binding: bind, Dispatch: &check, ExpectedInputs: retry.Inputs, Passed: true}
		for _, c := range spec.Contract.Acceptance {
			if c.Kind != ports.CommandCriterion {
				continue
			}
			receipt := ports.CheckReceipt{Criterion: c.ID, State: "passed", Proof: ports.ProofRef{
				Source: ports.ProofHostCheck, Instance: site.Instance, Event: &check, Binding: bind}}
			for _, argv := range c.Checks {
				receipt.Invocations = append(receipt.Invocations, ports.CheckInvocation{Argv: argv, Passed: true})
			}
			digest, err := contract.CheckEvidenceDigest(spec, bind, receipt)
			must(err)
			receipt.Proof.ReceiptID = string(digest)
			batch.Receipts = append(batch.Receipts, receipt)
		}
		must(node.SaveChecks(ctx, batch))
		input := retry.Inputs.Digest
		dispatch := map[string]any{"source": "reviewer", "attempt": retry.Run.Attempt, "product_id": product, "input_sha256": input,
			"phase": ports.ReviewInitial, "round": round, "format_attempt": 0, "config_sha256": config, "prompt_sha256": successor.Digest("review")}
		detail, err := json.Marshal(dispatch)
		must(err)
		must(node.SaveProgress(ctx, ports.RunProgress{Run: retry.Run, Event: &ports.Event{Kind: "verification_dispatch_open", Detail: detail}}))
		events, err := node.Events(ctx, id, nil, 100)
		must(err)
		var ref ports.EventID
		for _, event := range events {
			if event.Kind == "verification_dispatch_open" {
				ref = event.Ref.ID
			}
		}
		if ref == 0 {
			t.Fatal("review dispatch missing")
		}
		detail, err = json.Marshal(map[string]any{"dispatch_id": ref, "source": "reviewer", "phase": ports.ReviewInitial, "round": round, "attempt": retry.Run.Attempt})
		must(err)
		must(node.SaveProgress(ctx, ports.RunProgress{Run: retry.Run, Event: &ports.Event{Kind: "verification_dispatch_resolved", Detail: detail}}))
		proof := successor.Digest("tripwire")
		verdict := ports.ReviewVerdict{Verdict: "request_changes", Summary: "repair fixture", Findings: []ports.Finding{{ID: "F", Severity: "blocker", Category: "correctness", Title: "fixture", File: "file.go", Lines: "L2", Evidence: "fixture evidence", RequiredFix: "handle error"}}}
		_, err = node.SaveReview(ctx, ports.ReviewReceipt{Binding: ports.ReviewerRequestBinding{Run: retry.Run, Round: round, Product: product, ConfigSHA: config, InputSHA: input, Phase: ports.ReviewInitial},
			Adapter: ports.ProviderCodex, Result: ports.ReviewResult{OK: true, Verdict: &verdict}, Tripwire: &ports.MutationWitness{State: ports.ObservationWitnessed, Before: proof, After: &proof}})
		must(err)
		intent = retry
	}
	var approved ports.RequestID
	if withGrant {
		reason := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
		row, err = node.Task(ctx, id)
		must(err)
		_, err = node.SettleRun(ctx, ports.RunOutcome{Run: intent.Run, State: "blocked", Reason: &reason, ExpectedRevision: row.Revision,
			ReviewQuestion: "Review budget", Stage: []byte(`{"stage_id":"review","turn":3,"execution_failures":1,"review_rework_rounds":2}`)})
		must(err)
		pending, err := node.Questions(ctx, &id, nil)
		must(err)
		if len(pending) != 1 || pending[0].Kind != ports.ReviewBudgetQuestion {
			t.Fatal("missing member approval")
		}
		answer, err := node.RecordAnswer(ctx, id, ports.AnswerRequest{QuestionID: pending[0].ID, Answer: "3",
			Actor: ports.Caller{Authority: ports.LocalAuthority, Principal: "operator", Origin: ports.OriginCLI}})
		must(err)
		approved = answer.ID
		row, err = node.Task(ctx, id)
		must(err)
	} else {
		finish(intent, 1)
	}
	kind := ports.RunResume
	var imported ports.BudgetSnapshot
	if c.alreadyBound {
		snap, err := node.ReadStallSnapshot(ctx, target, nil)
		must(err)
		native, err := node.ReadBudgetHistory(ctx, head, snap.Version)
		must(err)
		sealed, err := ledger.SeedBudget(ctx, native)
		must(err)
		if sealed.Pending != 3 || sealed.Review.Used != 2 || sealed.Review.Limit != 2 {
			t.Fatal("grant changed before preparation", sealed)
		}
		prior := head
		rotate(2)
		head.Fence++
		change, err := ledger.ApplyBudgetEvent(ctx, ports.BudgetEvent{
			Run: ports.BudgetRun{Head: prior}, Step: ports.BudgetAdvance, Next: &head, NextReviewer: config,
			Receipt: snap.Version.Latest + 1, Evidence: successor.Digest("member-generation"),
		})
		must(err)
		imported = change.BudgetSnapshot
		if imported.Pending != 3 || imported.Approved != 0 || imported.Review.Limit != 2 || imported.Group != sealed.Group {
			t.Fatal("replacement consumed or discarded the grant", imported)
		}
		kind = ports.RunInitial
	} else {
		// The stable member now uses a distinct frozen reviewer, including its
		// provider binding. Generation-one evidence must still use generation one.
		changedDoc := ports.JSONDocument(`{"agent":{"kind":"codex","model":"replacement"},"max_review_rounds":2}`)
		changed, err := contract.NormalizeReviewerOverride(changedDoc)
		must(err)
		specDoc["reviewer"] = changed.Document
		raw, err = contract.Encode(specDoc)
		must(err)
		spec, err = contract.ReadFrozenTask(raw, contract.SHA256(raw), spec.Repo, "")
		must(err)
		head.Contract = spec.Digest
		rotate(2)
		noLaunch("run-00000000000000000000000000000050")
		chain := checkLocation(2)
		reviewers := 0
		for _, p := range chain.Inventory {
			if p.Role == "reviewer" {
				reviewers++
			}
			if p.Role == "reviewer" && p.Config != config || p.Source.Key.Generation != 1 || p.Source.Key.Task != id || p.Source.Site != site {
				t.Fatalf("historical placement lost: %+v", p.Source)
			}
		}
		if len(chain.Inventory) != 1+2*rounds || reviewers != rounds || config == row.Reviewer.Digest {
			t.Fatalf("earlier participants lost: %+v", chain.Inventory)
		}
		seal, err := node.ReadStallSnapshot(ctx, target, nil)
		must(err)
		source, err := node.ReadBudgetHistory(ctx, head, seal.Version)
		must(err)
		if withGrant {
			grants := 0
			for _, r := range source.Runs {
				for _, event := range r.Events {
					if event.Grant != nil {
						grants++
						if event.Grant.Question != approved || r.Prior == nil || r.Prior.Generation != 1 {
							t.Fatal("answer detached from its original member", event.Grant)
						}
					}
				}
			}
			if grants != 1 {
				t.Fatalf("recorded %d approvals across the generation boundary", grants)
			}
		}
		imported, err = ledger.SeedBudget(ctx, source)
		must(err)
		// Generation two already prepared once before the proven negative
		// launch. Replaying the archive must also replay that application.
		if withGrant && (imported.Approved != 3 || imported.Pending != 0 || imported.Review.Limit != 5) {
			t.Fatal("unaccounted historical grant", imported)
		}
	}
	if imported.Execution.Used != 1 || imported.Execution.Limit < 2 || imported.Open != 0 || imported.Review.Total != int64(rounds) || imported.Review.Used != rounds || imported.Policy.Reviewer != row.Reviewer.Digest {
		t.Fatal(imported)
	}
	must(node.PinExecutionBudget(ctx, ledger, head))
	next := launch("run-00000000000000000000000000000052", kind)
	current, err := node.PreparedBudgetRun(ctx, id, next.RunID)
	must(err)
	replay := func(step ports.BudgetStep) ports.BudgetDecision {
		t.Helper()
		pending, err := node.PendingBudgetEvents(ctx, current)
		must(err)
		if len(pending) != 1 || pending[0].Event.Step != step {
			t.Fatalf("pending %s: %+v", step, pending)
		}
		decision, err := ledger.ApplyBudgetEvent(ctx, pending[0].Event)
		must(err)
		reopen()
		if step == ports.BudgetPrepare {
			for _, change := range []func(*ports.BudgetDecision){
				func(d *ports.BudgetDecision) { d.Approved--; d.Review.Limit-- },
				func(d *ports.BudgetDecision) { d.GrantApplied = "different-answer" },
				func(d *ports.BudgetDecision) { d.Review.Used-- },
			} {
				altered := decision
				change(&altered)
				if err = node.ConfirmBudgetEvent(ctx, pending[0], altered); err == nil {
					t.Fatal("accepted a receipt with a substituted approval")
				}
				if _, err = node.ClaimRun(ctx, next); err == nil {
					t.Fatal("a conflicting approval released the executor")
				}
			}
		}
		// The authority committed. The execution journal did not record its reply.
		acks, err := (runtime.ExecutionBudget{Run: current, Ledger: ledger, Journal: node}).Reconcile(ctx)
		must(err)
		if len(acks) != 1 || acks[0].Cursor != decision.Cursor || acks[0].Version != decision.Version || acks[0].Permit != decision.Permit {
			t.Fatal("non-idempotent reply")
		}
		return decision
	}
	if _, err = node.ClaimRun(ctx, next); err == nil {
		t.Fatal("started before confirmation")
	}
	waiting, err := node.Run(ctx, next.RunID)
	must(err)
	if waiting.Preparation == nil || waiting.Preparation.Admission == nil || !waiting.Preparation.RetryPending {
		t.Fatal("lost admission at the launcher boundary")
	}
	gate := runtime.Launcher{Runs: node, Rows: node}
	if err = gate.ConfirmPreparation(ctx, id, next.RunID, processID, waiting.Preparation.Admission); err == nil {
		t.Fatal("split executor released without an authority")
	}
	gate.EffectAuthority = ledger
	// A rejected launcher must leave the real preparation available for
	// reconciliation, including any inherited but unapplied review grant.
	checkRejected := func(who ports.ProcessIdentity, admission ports.BudgetAdmission) {
		t.Helper()
		if err := gate.ConfirmPreparation(ctx, id, next.RunID, who, &admission); err == nil {
			t.Fatal("accepted a stale launch")
		}
		after, err := ledger.ReadBudget(ctx, loc)
		must(err)
		if after.Cursor != imported.Cursor || after.Version != imported.Version || after.Pending != imported.Pending || after.Approved != imported.Approved {
			t.Fatalf("rejected launch moved ledger version %d to %d, pending %d to %d, approved %d to %d",
				imported.Version, after.Version, imported.Pending, after.Pending, imported.Approved, after.Approved)
		}
	}
	stale := *waiting.Preparation.Admission
	stale.Version--
	checkRejected(processID, stale)
	wrongProcess := processID
	wrongProcess.PID++
	checkRejected(wrongProcess, *waiting.Preparation.Admission)
	if c.stopOnPrepare {
		// STOP lands after the authority commits and before the node saves
		// its response. Preserve the receipt, but do not release the process.
		gate.EffectAuthority = stopAfterPrepare{ledger, func() {
			_, err := node.RequestStop(ctx, ports.StopRequest{TaskID: id, ExpectedRun: &next.RunID})
			must(err)
		}}
		if err := gate.ConfirmPreparation(ctx, id, next.RunID, processID, waiting.Preparation.Admission); err == nil {
			t.Fatal("STOP during confirmation released the executor")
		}
		reopen()
		stopped, err := node.Run(ctx, next.RunID)
		must(err)
		if !stopped.Stop || stopped.Preparation == nil || stopped.Preparation.RetryPending || stopped.Preparation.RetryAuthority == nil ||
			stopped.Preparation.RetryAuthority.GrantApplied != approved {
			t.Fatal("stopped preparation lost the confirmed grant")
		}
		if _, err := node.ClaimRun(ctx, next); err == nil {
			t.Fatal("stopped run claimed the launch")
		}
		after, err := ledger.ReadBudget(ctx, loc)
		must(err)
		if after.Pending != 0 || after.Approved != 3 || after.Version != imported.Version+1 || after.Review.Used != rounds || after.Review.Limit != 5 {
			t.Fatal("stopped preparation miscounted the grant", after)
		}
		return
	}
	prepared := replay(ports.BudgetPrepare)
	gate.Rows, gate.Runs, gate.EffectAuthority = node, node, ledger
	must(gate.ConfirmPreparation(ctx, id, next.RunID, processID, waiting.Preparation.Admission))
	if withGrant {
		after, err := ledger.ReadBudget(ctx, loc)
		must(err)
		want := approved
		if !c.alreadyBound {
			want = ""
		}
		if prepared.GrantApplied != want || after.Version != imported.Version+1 || after.Cursor != prepared.Cursor ||
			after.Pending != 0 || after.Approved != 3 || after.Review.Limit != 5 || after.Review.Used != rounds {
			t.Fatal("preparation replay did not preserve the absolute grant", prepared, after)
		}
	}
	if prepared.Execution.Used != 1 || prepared.Execution.Reserved != 0 || prepared.Review.Used != rounds || prepared.Review.Reserved != 0 {
		t.Fatal(prepared)
	}
	run, err = node.ClaimRun(ctx, next)
	must(err)
	if err = gate.ConfirmPreparation(ctx, id, next.RunID, processID, waiting.Preparation.Admission); err == nil {
		t.Fatal("claimed executor could be released a second time")
	}
	b := run.Binding
	b.Task, b.Attempt = target, 1
	if site.Authority == ports.ClusterAuthority && (b.OwnerEpoch == nil || *b.OwnerEpoch != current.OwnerEpoch) {
		t.Fatal("unbound owner epoch after preparation confirmation")
	}
	actual := open(b)
	stopPending := func(ref ports.EventRef) {
		t.Helper()
		before, err := ledger.ReadBudget(ctx, loc)
		must(err)
		count := 3
		if c.stopBeforeAck == ports.BudgetReviewCall {
			count++ // The interrupted logical round also closes.
		}
		stop := ports.StopRequest{TaskID: id, ExpectedRun: &next.RunID}
		_, err = node.RequestStop(ctx, stop)
		must(err)
		if c.stopBeforeAck == ports.BudgetWorker {
			must(node.ResolveDispatch(ctx, actual, ports.EffectNotIssued, nil))
		} else {
			must(node.SettleVerificationExit(ctx, ports.VerificationExit{Run: b, Dispatch: ref,
				Executor: processID, Reason: ports.ErrStopped, Unissued: true}))
		}
		must(node.SettleStop(ctx, stop, ports.ProcessExited))
		reopen()
		pending, err := node.PendingBudgetEvents(ctx, current)
		must(err)
		if len(pending) != count || pending[0].Event.Step != ports.BudgetReserve ||
			pending[1].Event.Step != ports.BudgetSettle || pending[count-1].Event.Step != ports.BudgetClose {
			t.Fatal("lost queued reservation, non-issue or close")
		}
		first, err := ledger.ApplyBudgetEvent(ctx, pending[0].Event)
		must(err)
		if first.Permit == "" || pending[1].Event.Permit != first.Permit || first.Execution.Reserved+first.Verification.Reserved+first.Review.Reserved != 1 {
			t.Fatal("negative receipt not bound to original reservation")
		}
		reopen()
		acks, err := (runtime.ExecutionBudget{Run: current, Ledger: ledger, Journal: node}).Reconcile(ctx)
		must(err)
		if len(acks) != count || acks[1].Permit != first.Permit {
			t.Fatal("wrong settlement")
		}
		reopen()
		left, err := node.PendingBudgetEvents(ctx, current)
		must(err)
		snap, err := ledger.ReadBudget(ctx, loc)
		must(err)
		if len(left) != 0 || snap.Open != 0 || snap.Uncertain != 0 || snap.Execution.Reserved+snap.Verification.Reserved+snap.Review.Reserved != 0 ||
			snap.Execution.Used != before.Execution.Used || snap.Review.Used != before.Review.Used || snap.Verification.Used != before.Verification.Used {
			t.Fatal("unissued call stranded or charged", snap)
		}
	}
	if c.stopBeforeAck == ports.BudgetWorker {
		stopPending(actual.Ref)
		return
	}
	reserved := replay(ports.BudgetReserve)
	if reserved.Execution.Reserved != 1 || reserved.Open != 1 {
		t.Fatal(reserved)
	}
	witness, err := node.IssueBudgetEffect(ctx, b, current, ports.BudgetWorker, actual.Ref.ID)
	must(err)
	issued := replay(ports.BudgetIssue)
	if issued.Permit != reserved.Permit {
		t.Fatal("changed permit")
	}
	effects := 0
	provider := workerAdapter(func(request ports.WorkerRequest) (ports.WorkerResult, error) {
		if request.Dispatch.Ref.ID != actual.Ref.ID || request.Dispatch.Run.RunID != current.Run {
			t.Fatal("intent changed")
		}
		state, readErr := ledger.ReadBudget(ctx, loc)
		must(readErr)
		if state.Execution.Reserved != 1 || state.Open != 1 || state.Uncertain != 0 {
			t.Fatalf("unadmitted call %+v", state)
		}
		effects++
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}, nil
	})
	var returned ports.WorkerResult
	invoke := func() {
		t.Helper()
		ok, err := (runtime.ExecutionBudget{Run: current, Ledger: ledger, Journal: node}).Claim(ctx, b, witness)
		must(err)
		if ok {
			returned, err = provider.RunWorker(ctx, ports.WorkerRequest{Dispatch: actual})
			must(err)
		}
	}
	invoke()
	reopen()
	invoke()
	if effects != 1 {
		t.Fatal(effects)
	}
	must(node.ResolveDispatch(ctx, actual, ports.EffectApplied, nil))
	progress(actual, "worker_finished", map[string]any{"reported": returned.Reported, "status": returned.Status})
	reopen()
	settled := replay(ports.BudgetSettle)
	if settled.Open != 0 || settled.Execution.Used != 1 || settled.Execution.Reserved != 0 {
		t.Fatal(settled)
	}
	if c.stopBeforeAck == ports.BudgetChecks {
		product := successor.Product("pending-check")
		check, err := node.OpenCheckDispatch(ctx, ports.CheckRequest{Binding: b, Worktree: work,
			Snapshot: &product, Inputs: actual.Inputs, Criteria: spec.Contract.Acceptance})
		must(err)
		stopPending(check)
		return
	}
	// Both connections start with a genuinely unseen key. Persist the
	// native disposition, lose its acknowledgement, and re-read the same
	// absolute use through the independent authority.
	product := successor.Product("guardrail")
	must(node.SaveProgress(ctx, ports.RunProgress{Run: b, Stage: []byte(`{"stage_id":"verify","turn":1}`)}))
	progress(actual, "guardrail_violation", map[string]any{
		"product_id": product, "input_revision": actual.Inputs.Revision, "input_sha256": actual.Inputs.Digest,
		"violations": []task.GuardrailViolation{{Rule: "protected_paths", Path: "a", Change: "modified"}},
	})
	held := replay(ports.BudgetReserve)
	if held.Open != 1 || held.Verification.Reserved != 1 {
		t.Fatal(held)
	}
	req := ports.VerificationDecision{Run: b, Product: product, Ledger: ledger, Input: actual.Inputs, Guardrail: true, RepairEligible: true}
	disposition, err := node.DecideVerification(ctx, req)
	must(err)
	if len(disposition.Issues) != 1 || !disposition.RepairAuthorized || disposition.Issues[0].AutoReworks != 1 {
		t.Fatal(disposition)
	}
	reopen()
	charged := replay(ports.BudgetSettle)
	if charged.Open != 0 || charged.Verification.Reserved != 0 || charged.Verification.Used != 1 ||
		charged.RepairPermit == "" || len(charged.Issues) != 1 || charged.Issues[0].AutoReworks != 1 {
		t.Fatal(charged)
	}
	usage, err := ledger.BudgetIssueUsage(ctx, loc, disposition.Issues[0].VerificationIssueKey)
	must(err)
	if usage.Event != disposition.Event || usage.AutoReworks != 1 || usage.Product != product {
		t.Fatalf("lost first disposition on reopen: %+v", usage)
	}
	// The logical round starts before the first external reviewer call.
	// Both of its journal entries must survive a restart before either ack.
	round := map[string]any{"round": 1, "config_sha256": row.Reviewer.Digest,
		"product_id": successor.Product("round"), "input_sha256": actual.Inputs.Digest}
	progress(actual, "review_round", round)
	reopen()
	session := runtime.ExecutionBudget{Run: current, Ledger: ledger, Journal: node}
	decisions, err := session.Reconcile(ctx)
	must(err)
	if len(decisions) != 2 || decisions[0].Phase != "reserved" || decisions[1].Phase != "issued" ||
		decisions[0].Permit != decisions[1].Permit || decisions[1].Review.Reserved != 1 || decisions[1].Open != 1 {
		t.Fatalf("round admission after restart: %+v", decisions)
	}
	call := map[string]any{"source": "reviewer", "round": 1, "phase": ports.ReviewInitial, "format_attempt": 0,
		"owner": b.Owner, "owner_epoch": b.OwnerEpoch,
		"config_sha256": row.Reviewer.Digest, "product_id": round["product_id"], "input_sha256": actual.Inputs.Digest}
	progress(actual, "verification_dispatch_open", call)
	queue, err := node.PendingBudgetEvents(ctx, current)
	must(err)
	if len(queue) != 1 || queue[0].Event.Action.RoundPermit != decisions[1].Permit {
		t.Fatalf("call detached from recovered round: %+v", queue)
	}
	child := queue[0].Event.Action.Intent
	if c.stopBeforeAck == ports.BudgetReviewCall {
		ref := actual.Ref
		ref.ID = child
		stopPending(ref)
		return
	}
	callHeld := replay(ports.BudgetReserve)
	if callHeld.Open != 2 || callHeld.Review.Reserved != 1 {
		t.Fatal(callHeld)
	}
	callWitness, err := node.IssueBudgetEffect(ctx, b, current, ports.BudgetReviewCall, child)
	must(err)
	replay(ports.BudgetIssue)
	claimed, err := (runtime.ExecutionBudget{Run: current, Ledger: ledger, Journal: node}).Claim(ctx, b, callWitness)
	must(err)
	if !claimed {
		t.Fatal("review effect was not admitted")
	}
	turn := actual
	turn.Ref.ID = child
	progress(turn, "verification_dispatch_resolved", call)
	call["protocol"], call["code"] = "INVALID_PROTOCOL", "INVALID_PROTOCOL"
	progress(turn, "review_call_validated", call)
	validated := replay(ports.BudgetSettle)
	if validated.Open != 1 || validated.Review.Reserved != 1 || validated.Review.Used != rounds {
		t.Fatal(validated)
	}
	round["state"] = ports.EffectRejected
	progress(actual, "review_round_aborted", round)
	aborted := replay(ports.BudgetSettle)
	if aborted.Open != 0 || aborted.Review.Reserved != 0 || aborted.Review.Used != rounds {
		t.Fatalf("round abort: %+v", aborted)
	}
	finish(actual, 1)
	closed := replay(ports.BudgetClose)
	pending, err := node.PendingBudgetEvents(ctx, current)
	must(err)
	if len(pending) != 0 || closed.Open != 0 || closed.Review.Used != rounds || closed.Review.Total != int64(rounds) || closed.Execution.Total != 1 || closed.Uncertain != 0 || effects != 1 {
		t.Fatal(closed, effects)
	}
	if withGrant {
		after, err := ledger.ReadBudget(ctx, loc)
		must(err)
		if after.Pending != 0 || after.Approved != 3 || after.Review.Limit != 5 {
			t.Fatal("approval changed on restart", after)
		}
	}
	// A proven negative launch before installation has no authority effect.
	must(node.PinExecutionBudget(ctx, ledger, head))
	cancelIntent, canceled := reserveLaunch("run-00000000000000000000000000000054", ports.RunResume)
	_, err = node.SettleRunLaunch(ctx, ports.LaunchSettlement{Intent: cancelIntent, State: ports.EffectNotIssued})
	must(err)
	reopen()
	untouched, err := ledger.ReadBudget(ctx, loc)
	must(err)
	if untouched.Cursor != closed.Cursor || untouched.Version != closed.Version || effects != 1 {
		t.Fatal("non-launch changed the authority")
	}
	if _, err = node.ClaimRun(ctx, canceled); err == nil {
		t.Fatal("negative launch claimed")
	}
	row, err = node.Task(ctx, id)
	must(err)
	// STOP is available before the independent preparation confirmation.
	// The unclaimed launch still needs reconciliation. The acknowledgement
	// alone does not remove the native execution-unknown fence.

	must(node.PinExecutionBudget(ctx, ledger, head))
	stopped := launch("run-00000000000000000000000000000053", ports.RunResume)
	current, err = node.PreparedBudgetRun(ctx, id, stopped.RunID)
	must(err)
	stop := ports.StopRequest{TaskID: id, ExpectedRun: &stopped.RunID}
	_, err = node.RequestStop(ctx, stop)
	must(err)
	must(node.SettleStop(ctx, stop, ports.ProcessExited))
	stoppedTask, err := node.Task(ctx, id)
	must(err)
	seen, err := node.PendingBudgetEvents(ctx, current)
	must(err)
	if !stoppedTask.Stop || stoppedTask.Summary.State != "blocked" || stoppedTask.Summary.Blocker == nil || *stoppedTask.Summary.Blocker != ports.ErrExecutionUnknown || len(seen) != 1 {
		t.Fatalf("STOP barrier %s, code %v pending %d", stoppedTask.Summary.State, stoppedTask.Summary.Blocker, len(seen))
	}
	reopen()
	if _, err = node.ClaimRun(ctx, stopped); err == nil {
		t.Fatal("stopped execution claimed")
	}
	approvals, err := (runtime.ExecutionBudget{Run: current, Ledger: ledger, Journal: node}).Reconcile(ctx)
	must(err)
	if len(approvals) != 1 || approvals[0].Phase != "prepared" || approvals[0].Execution.Total != 1 || approvals[0].Open != 0 || effects != 1 {
		t.Fatalf("wrong number of decisions on STOP %d", len(approvals))
	}
	if _, err = node.ClaimRun(ctx, stopped); err == nil {
		t.Fatal("late admission overrode STOP")
	}
	if _, err = node.ReadTakeoverSource(ctx, target); err == nil {
		t.Fatal("unknown launch authorized takeover")
	}

}

type workerAdapter func(ports.WorkerRequest) (ports.WorkerResult, error)

func (p workerAdapter) RunWorker(_ context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
	return p(r)
}

var _ ports.WorkerAdapter = workerAdapter(nil)
