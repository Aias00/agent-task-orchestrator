package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type r2Inspector struct {
	fixtureOwner
	members []ports.ProcessIdentity
}

func (p *r2Inspector) Inspect(_ context.Context, identity ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: identity, Disposition: ports.ProcessOther}, nil
}

func (p *r2Inspector) Members(context.Context, int) ([]ports.ProcessIdentity, error) {
	return p.members, nil
}

type r2Fixture struct {
	*Local
	ctx       context.Context
	inspector *r2Inspector
	task      ports.TaskRecord
	run       ports.RunRecord
}

const r2Run ports.RunID = "run-00000000000000000000000000000001"
const r2Next ports.RunID = "run-00000000000000000000000000000002"

func newR2Fixture(t *testing.T, publish bool, request *ports.RequestIntent) r2Fixture {
	t.Helper()
	return newR2FixtureWithVerificationPolicy(t, publish, request, "")
}

func newR2FixtureWithVerificationPolicy(t *testing.T, publish bool, request *ports.RequestIntent, policy ports.VerificationPolicy) r2Fixture {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	path := filepath.Join(home, "ato.db")
	if err := InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	inspector := &r2Inspector{fixtureOwner: fixtureOwner{birth: "r2-owner"}}
	s, err := OpenLocal(ctx, path, fixtureCodec{}, "r2-fixture", false, inspector)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	b := ports.TaskBinding{ID: fixtureTask, Kind: ports.StandaloneTask, Repository: ports.Repository{Root: home, Key: ports.RepoKey(filepath.Join(home, ".git"))}}
	specDoc := `{"schema_version":1,"worker_contract":{"acceptance":[{"id":"check","kind":"command","checks":[["fixture","--literal"]]}]}}`
	if publish {
		specDoc = strings.Replace(specDoc, `"acceptance":`, `"commit_on_completion":true,"acceptance":`, 1)
	}
	if policy != "" {
		specDoc = strings.Replace(specDoc, `"acceptance":`, `"verification_policy":"`+string(policy)+`","acceptance":`, 1)
	}
	spec := ports.FrozenSpec{Base: ports.GitOID(strings.Repeat("1", 40)), Digest: contract.SHA256([]byte(specDoc)), Document: record.Document(specDoc)}
	wt := ports.Worktree{Task: b, Path: filepath.Join(home, "checkout"), Ref: "ato/" + string(b.ID), Base: spec.Base}
	row, err := s.CreateTask(ctx, ports.TaskCreation{
		Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Spec: spec, Worktree: &wt,
			Reviewer: &ports.ReviewerConfig{Document: record.Document(`{"agent":{"kind":"codex"}}`)}},
		Run: &ports.RunPreparation{Task: b, RunID: r2Run, Kind: ports.RunInitial, Frozen: spec, Request: request},
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Run(ctx, r2Run)
	if err != nil {
		t.Fatal(err)
	}
	return r2Fixture{s, ctx, inspector, row, run}
}

func (f *r2Fixture) claim(t *testing.T, id ports.RunID) {
	t.Helper()
	r, err := f.ClaimRun(f.ctx, ports.RunClaim{TaskID: f.task.Summary.Task.ID, RunID: id,
		Identity: ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}})
	if err != nil {
		t.Fatal(err)
	}
	r.Binding.Attempt = 1
	f.run = r
}

func (f r2Fixture) openChecks(t *testing.T) (ports.CheckSet, ports.Product) {
	t.Helper()
	b := f.run.Binding
	snap, err := f.FreezeInputs(f.ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	id := ports.ProductID("product-" + strings.Repeat("a", 64))
	req := ports.CheckRequest{Binding: b, Worktree: *f.task.Worktree, Snapshot: &id, Inputs: snap, Criteria: f.task.Spec.Contract.Acceptance}
	ref, err := f.OpenCheckDispatch(f.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	binding := ports.ProofBinding{TaskID: b.Task.ID, RunID: &b.RunID, Attempt: &b.Attempt, ProductID: &id, Base: &f.task.Spec.Base, Input: &snap}
	invocations := []ports.CheckInvocation{{Argv: []string{"fixture", "--literal"}, ExitCode: 0, Passed: true}}
	hash, err := contract.CheckReceiptDigest(fixtureTask, "check", "passed", invocations)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := contract.ProductChecksDigest([]string{string(hash)})
	if err != nil {
		t.Fatal(err)
	}
	proof := ports.ProofRef{Source: ports.ProofHostCheck, Instance: ref.SourceInstance, Event: &ref, Binding: binding, ReceiptID: string(hash)}
	p := ports.Product{ID: id, Run: b, Base: f.task.Spec.Base, Branch: f.task.Worktree.Ref, ChecksSHA256: checks,
		InputRevision: &snap.Revision, InputSHA256: &snap.Digest}
	doc, err := record.JSON(map[string]any{"product_id": p.ID, "run_id": b.RunID, "base": p.Base, "checks_sha256": p.ChecksSHA256,
		"task_input": map[string]any{"revision": snap.Revision, "sha256": snap.Digest, "run_id": b.RunID}})
	if err != nil {
		t.Fatal(err)
	}
	p.Document = record.Document(doc)
	return ports.CheckSet{Run: b, Binding: binding, Passed: true, Dispatch: &ref, ExpectedInputs: snap,
		Receipts: []ports.CheckReceipt{{Proof: proof, Criterion: "check", State: "passed", Invocations: invocations}}}, p
}

func TestR2DriftPreservesReceiptAndRejectsForeignReplay(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	original := set.Receipts[0]
	foreign := r2Next
	set.Receipts[0].Proof.Binding.RunID = &foreign
	if err := f.SaveChecks(f.ctx, set); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("foreign receipt was accepted: %v", err)
	}
	set.Receipts[0] = original
	set.Receipts[0].Proof.Binding.ProductID = nil
	failure := ports.ErrProductChanged
	set.Passed, set.Failure = false, &failure
	for i := 0; i < 2; i++ {
		if err := f.SaveChecks(f.ctx, set); err != nil {
			t.Fatalf("drift settlement or exact replay failed: %v", err)
		}
	}
	rows, err := f.CurrentChecks(f.ctx, fixtureTask, &f.run.Binding.RunID)
	if err != nil || len(rows) != 1 || rows[0].State != "passed" || rows[0].Proof.ReceiptID != original.Proof.ReceiptID ||
		rows[0].Proof.Binding.ProductID != nil || len(rows[0].Invocations) != 1 || rows[0].Invocations[0].ExitCode != 0 {
		t.Fatalf("command evidence changed: %v %v", rows, err)
	}
	failure = ports.ErrGuardrailViolation
	if err := f.SaveChecks(f.ctx, set); !record.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("replay with another batch reason was accepted: %v", err)
	}
	failure = ports.ErrProductChanged
	set.Receipts[0] = original
	if err := f.SaveChecks(f.ctx, set); !record.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("replay with another receipt product was accepted: %v", err)
	}
}

func TestR2StopExitRejectsReusedPIDWithGroupMembers(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	child := ports.ProcessIdentity{PID: 9217, Birth: "original-child"}
	if err := f.RecordChild(f.ctx, f.run.Binding, &child); err != nil {
		t.Fatal(err)
	}
	stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
	if _, err := f.RequestStop(f.ctx, stop); err != nil {
		t.Fatal(err)
	}
	if err := f.SaveChecks(f.ctx, set); !record.Is(err, ports.ErrStopped) {
		t.Fatalf("STOP persisted normal success: %v", err)
	}
	exit := ports.VerificationExit{Run: f.run.Binding, Dispatch: *set.Dispatch, Executor: *f.run.Executor, Reason: ports.ErrStopped}
	f.inspector.members = []ports.ProcessIdentity{{PID: child.PID, Birth: "different-child"}}
	if err := f.SettleVerificationExit(f.ctx, exit); !record.Is(err, ports.ErrCleanupBlocked) {
		t.Fatalf("PID reuse cleared a live group: %v", err)
	}
	f.inspector.members = nil
	for i := 0; i < 2; i++ {
		if err := f.SettleVerificationExit(f.ctx, exit); err != nil {
			t.Fatalf("verified exit or exact replay failed: %v", err)
		}
	}
	if err := f.SettleStop(f.ctx, stop, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	row, err := f.Task(f.ctx, fixtureTask)
	if err != nil || row.Summary.State != "stopped" {
		t.Fatalf("STOP did not settle: %v %v", row.Summary, err)
	}
	checks, err := f.CurrentChecks(f.ctx, fixtureTask, nil)
	if err != nil || len(checks) != 0 {
		t.Fatalf("exit added check evidence: %v %v", checks, err)
	}
}

func TestR2PreparedRequestAndUnclaimedLaunchOutcomes(t *testing.T) {
	for _, state := range []ports.EffectState{ports.EffectNotIssued, ports.EffectUnknown} {
		t.Run(string(state), func(t *testing.T) {
			taskID := fixtureTask
			req := ports.RequestIntent{Caller: ports.Caller{Principal: "@local", Authority: ports.LocalAuthority}, Operation: ports.OpSubmit,
				Key: "synthetic-submit", Digest: contract.SHA256([]byte("{}")), TaskID: &taskID}
			f := newR2Fixture(t, false, &req)
			anchor := ports.LaunchIntent{Run: f.run.Binding, Spec: f.task.Spec.Digest, Request: &req,
				Token: contract.SHA256([]byte("fixture-launch")), Launcher: ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}}
			if err := f.ReserveRunLaunch(f.ctx, anchor); err != nil {
				t.Fatal(err)
			}
			if err := f.ReserveRunLaunch(f.ctx, anchor); !record.Is(err, ports.ErrRequestConflict) {
				t.Fatalf("duplicate reservation: %v", err)
			}
			var process *ports.ProcessIdentity
			if state == ports.EffectUnknown {
				process = &ports.ProcessIdentity{PID: 9217, Birth: "observed-before-registration"}
			}
			settlement := ports.LaunchSettlement{Intent: anchor, State: state, Process: process}
			if receipt, err := f.SettleRunLaunch(f.ctx, settlement); err != nil || receipt.State != state {
				t.Fatalf("launch settlement: %+v %v", receipt, err)
			}
			run, err := f.PreparedRequestRun(f.ctx, f.task.Summary.Task, req)
			if err != nil || run.Binding.RunID != r2Run || run.Launch == nil || run.Launch.Receipt.State != state || run.Launch.Claimed {
				t.Fatalf("request lost its original launch: %+v %v", run, err)
			}
			row, err := f.Task(f.ctx, fixtureTask)
			if err != nil {
				t.Fatal(err)
			}
			r := ports.RunPreparation{Task: row.Summary.Task, RunID: r2Next, Kind: ports.RunResume, ExpectedRowRevision: row.Revision, Frozen: row.Spec}
			resume := req
			resume.Key, resume.Operation = "synthetic-resume", ports.OpResume
			r.Request = &resume
			_, err = f.PrepareRun(f.ctx, r)
			if state == ports.EffectUnknown && !record.Is(err, ports.ErrExecutionUnknown) || state == ports.EffectNotIssued && err != nil {
				t.Fatalf("unsafe or blocked resume after %s: %v", state, err)
			}
			if state == ports.EffectNotIssued {
				prepared, err := f.PreparedRequestRun(f.ctx, row.Summary.Task, resume)
				if err != nil || prepared.Binding.RunID != r2Next {
					t.Fatalf("resume request did not retain original run: %+v %v", prepared, err)
				}
				resume.Digest = contract.SHA256([]byte("{\"changed\":true}"))
				if _, err = f.PreparedRequestRun(f.ctx, row.Summary.Task, resume); !record.Is(err, ports.ErrRequestConflict) {
					t.Fatalf("changed resume request borrowed prior run: %v", err)
				}
			}
		})
	}
}

func TestR2ReservedLaunchRequiresTokenAndProcessRegistration(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	identity := ports.ProcessIdentity{PID: os.Getpid(), Birth: f.inspector.birth}
	intent := ports.LaunchIntent{Run: f.run.Binding, Spec: f.task.Spec.Digest,
		Token: contract.SHA256([]byte("fixture-launch")), Launcher: identity}
	if err := f.ReserveRunLaunch(f.ctx, intent); err != nil {
		t.Fatal(err)
	}
	claim := ports.RunClaim{TaskID: f.task.Summary.Task.ID, RunID: r2Run, Identity: identity}
	if err := f.MarkRunStarted(f.ctx, claim); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("mark without reserved token: %v", err)
	}
	claim.LaunchToken = intent.Token
	if _, err := f.ClaimRun(f.ctx, claim); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("claim before process registration: %v", err)
	}
	if err := f.MarkRunStarted(f.ctx, claim); err != nil {
		t.Fatal(err)
	}
	wrong := claim
	wrong.LaunchToken = contract.SHA256([]byte("other-launch"))
	if _, err := f.ClaimRun(f.ctx, wrong); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("claim with wrong token: %v", err)
	}
	if _, err := f.ClaimRun(f.ctx, claim); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ClaimRun(f.ctx, claim); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("second owner claim: %v", err)
	}
}

func TestR2CleanupReplaysPreparedWitnessAfterRemovedCheckout(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	stop := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: &f.run.Binding.RunID}
	if _, err := f.RequestStop(f.ctx, stop); err != nil {
		t.Fatal(err)
	}
	if err := f.SettleStop(f.ctx, stop, ports.ProcessExited); err != nil {
		t.Fatal(err)
	}
	row, err := f.Task(f.ctx, fixtureTask)
	if err != nil {
		t.Fatal(err)
	}
	retained, removerCalls := 0, 0
	removed := false
	head := f.task.Spec.Base
	lost := errors.New("synthetic interrupted removal")
	effect := ports.WorktreeRemoval{
		Validate: func(context.Context, ports.Worktree) error { return nil },
		Retain: func(context.Context, ports.Worktree) (ports.RemovalWitness, error) {
			retained++
			return ports.RemovalWitness{Head: &head}, nil
		},
		Remove: func(_ context.Context, _ ports.Worktree, receipt ports.RemovalWitness) error {
			if receipt.Head == nil || *receipt.Head != head {
				t.Fatalf("lost prepared witness: %+v", receipt)
			}
			removerCalls++
			if !removed {
				removed = true
				return lost
			}
			return nil
		},
	}
	stale := row
	stale.Revision--
	if err = f.RemoveAndRecord(f.ctx, stale, effect); !record.Is(err, ports.ErrBindingChanged) || retained != 0 {
		t.Fatalf("stale revision reached retention: %v %d", err, retained)
	}
	if err = f.RemoveAndRecord(f.ctx, row, effect); err == nil {
		t.Fatal("simulated crash settled removal")
	}
	p := ports.RunPreparation{Task: row.Summary.Task, RunID: r2Next, Kind: ports.RunResume, ExpectedRowRevision: row.Revision, Frozen: row.Spec}
	if _, err = f.PrepareRun(f.ctx, p); !record.Is(err, ports.ErrCleanupBlocked) {
		t.Fatalf("resume bypassed unresolved removal: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err = f.RemoveAndRecord(f.ctx, row, effect); err != nil {
			t.Fatal(err)
		}
	}
	if retained != 1 || removerCalls != 2 {
		t.Fatalf("replayed retention or completed removal: retain=%d remove=%d", retained, removerCalls)
	}
}

func (f r2Fixture) approve(t *testing.T, p ports.Product, input ports.SHA256) {
	t.Helper()
	digest := contract.SHA256([]byte("unchanged read-only state"))
	_, err := f.SaveReview(f.ctx, ports.ReviewReceipt{
		Binding:  ports.ReviewerRequestBinding{Run: f.run.Binding, Product: p.ID, ConfigSHA: f.task.Reviewer.Digest, Round: 1, InputSHA: input},
		Adapter:  f.task.Reviewer.Agent.Kind,
		Result:   ports.ReviewResult{OK: true, Verdict: &ports.ReviewVerdict{Verdict: "approve"}},
		Tripwire: &ports.MutationWitness{Before: digest, After: &digest, State: ports.ObservationWitnessed},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (f r2Fixture) current(t *testing.T) ports.TaskRecord {
	t.Helper()
	row, err := f.Task(f.ctx, fixtureTask)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func (f *r2Fixture) finishWorker(t *testing.T, run ports.RunID) {
	t.Helper()
	f.claim(t, run)
	for _, kind := range []string{"worker_started", "worker_finished"} {
		e := &ports.Event{Kind: kind, Detail: record.Document(`{"attempt":1,"status":"completed"}`)}
		if err := f.SaveProgress(f.ctx, ports.RunProgress{Run: f.run.Binding, Event: e}); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *r2Fixture) preparePublication(t *testing.T, run ports.RunID) (ports.GitCandidate, ports.RunOutcome) {
	t.Helper()
	f.finishWorker(t, run)
	checks, product := f.openChecks(t)
	if err := f.SaveChecks(f.ctx, checks); err != nil {
		t.Fatal(err)
	}
	// An unbound historical approval can satisfy its original run.
	f.approve(t, product, "")
	return f.openPublication(t, checks.ExpectedInputs, product)
}

func (f r2Fixture) openPublication(t *testing.T, inputs ports.InputSnapshot, product ports.Product) (ports.GitCandidate, ports.RunOutcome) {
	t.Helper()
	code := ports.ErrHostFinalizationPending
	outcome := ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &code, Product: &product,
		ExpectedInputs: inputs, ExpectedRevision: f.current(t).Revision}
	outcome.Stage, _ = json.Marshal(map[string]any{"run_id": f.run.Binding.RunID, "turn": f.run.Binding.Attempt, "execution_result": ports.ExecutionResult{TaskID: f.run.Binding.Task.ID, RunID: f.run.Binding.RunID, Attempt: f.run.Binding.Attempt, ProductID: product.ID, Summary: "Published work"}})
	if _, err := f.SettleRun(f.ctx, outcome); err != nil {
		t.Fatal(err)
	}
	pending := f.current(t)
	c := pending.HostGit.Candidate
	c.Run = f.run.Binding
	c.Expected, c.Tree, c.Commit = product.Base, ports.GitOID(strings.Repeat("2", 40)), ports.GitOID(strings.Repeat("3", 40))
	open, err := f.OpenPublication(f.ctx, c, inputs)
	if err != nil || open.State != ports.EffectPrepared {
		t.Fatalf("first candidate: %+v %v", open, err)
	}
	outcome.ExpectedRevision = f.current(t).Revision
	return c, outcome
}

func (f *r2Fixture) prepareRecheck(t *testing.T, run ports.RunID, checksOnly bool) (ports.CheckSet, ports.Product) {
	t.Helper()
	current := f.current(t)
	_, err := f.PrepareRun(f.ctx, ports.RunPreparation{Task: current.Summary.Task, RunID: run, Kind: ports.RunRecheck,
		Frozen: current.Spec, ExpectedRowRevision: current.Revision, VerificationOnly: true, ChecksOnly: checksOnly})
	if err != nil {
		t.Fatal(err)
	}
	f.claim(t, run)
	set, p := f.openChecks(t)
	if err = f.SaveChecks(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	return set, p
}

func TestR2BlockedPublicationRequiresChangedProductInDispatch(t *testing.T) {
	for _, scenario := range []string{"changed product", "same product", "missing starting product", "other dispatch", "different verified product"} {
		t.Run(scenario, func(t *testing.T) {
			f := newR2Fixture(t, true, nil)
			f.claim(t, r2Run)
			checks, product := f.openChecks(t)
			previous := ports.ProductID("product-" + strings.Repeat("b", 64))
			before := ports.AttemptSnapshot{Base: product.Base, Product: previous, Tree: ports.GitOID(strings.Repeat("2", 40))}
			after := ports.AttemptSnapshot{Base: product.Base, Product: product.ID, Tree: ports.GitOID(strings.Repeat("3", 40))}
			identity := ports.AttemptIdentity{Task: f.run.Binding.Task.ID, AttemptSelector: ports.AttemptSelector{Run: r2Run, Attempt: 1}}
			start := ports.AttemptBoundary{AttemptIdentity: identity, Dispatch: 7, Snapshot: &before}
			end := ports.AttemptBoundary{AttemptIdentity: identity, Dispatch: 7, Snapshot: &after}
			switch scenario {
			case "same product":
				before.Product = after.Product
			case "missing starting product":
				before.Product = ""
			case "other dispatch":
				start.Dispatch = 6
			case "different verified product":
				after.Product = ports.ProductID("product-" + strings.Repeat("c", 64))
			}
			save := func(kind string, detail any) {
				t.Helper()
				data, err := record.JSON(detail)
				if err != nil {
					t.Fatal(err)
				}
				event := &ports.Event{Kind: kind, Detail: record.Document(data)}
				if err := f.SaveProgress(f.ctx, ports.RunProgress{Run: f.run.Binding, Event: event}); err != nil {
					t.Fatal(err)
				}
			}
			save("worker_started", map[string]any{"attempt": 1, "dispatch_id": 7})
			save(ports.AttemptBeforeEvent, start)
			save(ports.AttemptAfterEvent, end)
			save("worker_finished", map[string]any{"attempt": 1, "dispatch_id": 7, "status": "blocked", "reported": true, "exit_code": 0, "acceptance_suggestions": []string{"check"}})
			if err := f.SaveChecks(f.ctx, checks); err != nil {
				t.Fatal(err)
			}
			f.approve(t, product, "")
			code := ports.ErrHostFinalizationPending
			_, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &code, Product: &product,
				ExpectedInputs: checks.ExpectedInputs, ExpectedRevision: f.current(t).Revision})
			row := f.current(t)
			if scenario == "changed product" {
				if err != nil || row.HostGit == nil || row.HostGit.State != ports.EffectPrepared {
					t.Fatalf("changed verified product did not enter publication: %+v, %v", row.HostGit, err)
				}
				return
			}
			var api *ports.APIError
			if !errors.As(err, &api) || api.Code != ports.ErrInvalidEvidence || row.HostGit != nil {
				t.Fatalf("publication was not rejected for invalid attempt evidence: %+v, %v", row.HostGit, err)
			}
		})
	}
}

func TestR2PublicationAndRecheckPreserveOriginalGitReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, missingEvent string
	}{
		{name: "complete publication history"},
		{name: "pending-only event history", missingEvent: "completion"},
		{name: "completion with only the opening pending event", missingEvent: "candidate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testR2PublicationAndRecheckPreserveOriginalGitReceipt(t, tc.missingEvent)
		})
	}
}

func testR2PublicationAndRecheckPreserveOriginalGitReceipt(t *testing.T, missingEvent string) {
	t.Helper()
	f := newR2Fixture(t, true, nil)
	c, outcome := f.preparePublication(t, r2Run)
	calls := 0
	gitApplied := false
	crash := func(context.Context) (ports.GitPublication, error) {
		calls++
		gitApplied = true
		return ports.GitPublication{Candidate: c, State: ports.EffectApplied, RefHead: &c.Commit}, errors.New("synthetic loss after ref CAS")
	}
	stale := outcome
	stale.ExpectedRevision--
	if _, err := f.PublishAndFinish(f.ctx, c, stale, crash); err == nil || calls != 0 {
		t.Fatalf("stale publication crossed writer fence: %v count=%d", err, calls)
	}
	if _, err := f.PublishAndFinish(f.ctx, c, outcome, crash); err == nil || !gitApplied {
		t.Fatalf("injected loss did not follow effect: %v applied=%v", err, gitApplied)
	}
	reopened, err := f.OpenPublication(f.ctx, c, outcome.ExpectedInputs)
	if err != nil || reopened.State != ports.EffectUnknown || f.current(t).Summary.State != "blocked" {
		t.Fatalf("lost settlement discarded the candidate: %+v %v", reopened, err)
	}
	if _, err = f.PublishAndFinish(f.ctx, c, outcome, func(context.Context) (ports.GitPublication, error) {
		return ports.GitPublication{Candidate: c, State: ports.EffectApplied, RefHead: &c.Commit}, nil
	}); err != nil {
		t.Fatal(err)
	}
	original := f.current(t)
	runResult, readErr := f.Run(f.ctx, r2Run)
	if readErr != nil || !strings.Contains(string(runResult.Stage), "Published work") {
		t.Fatalf("recovery lost same-run result: %s %v", runResult.Stage, readErr)
	}
	receipt, err := receiptFromProduct(original.Product)
	if err != nil || original.Summary.State != "completed" {
		t.Fatalf("reconciliation did not complete: %+v %v", original.Summary, err)
	}
	switch missingEvent {
	case "candidate":
		f.removePendingPublicationEvent(t, r2Run, true)
	case "completion":
		// Model legacy event history where completion survived only in the product.
		if err := f.write(f.ctx, func(tx *sql.Tx) error {
			return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `DELETE FROM events
				WHERE task_id=? AND run_id=? AND kind='host_git_finalization'
					AND json_extract(detail_json,'$.state')='completed'`, fixtureTask, r2Run)
		}); err != nil {
			t.Fatal(err)
		}
	}
	set, checked := f.prepareRecheck(t, r2Next, true)
	outcome = ports.RunOutcome{Run: f.run.Binding, State: "completed", Product: &checked, ExpectedInputs: set.ExpectedInputs,
		ExpectedRevision: f.current(t).Revision}
	observe := func(context.Context) error { return nil }
	if _, err = f.SettleRecheck(f.ctx, outcome, observe); !record.Is(err, "REVIEW_REQUIRED") {
		t.Fatalf("old approval without input witness passed: %v", err)
	}
	reason := ports.ErrorCode("REVIEW_REQUIRED")
	outcome.State, outcome.Reason = "blocked", &reason
	if _, err = f.SettleRun(f.ctx, outcome); err != nil {
		t.Fatal(err)
	}
	const third ports.RunID = "run-00000000000000000000000000000003"
	set, checked = f.prepareRecheck(t, third, false)
	f.approve(t, checked, set.ExpectedInputs.Digest)
	outcome = ports.RunOutcome{Run: f.run.Binding, State: "completed", Product: &checked, ExpectedInputs: set.ExpectedInputs,
		ExpectedRevision: f.current(t).Revision}
	if _, err = f.SettleRecheck(f.ctx, outcome, observe); err != nil {
		t.Fatal(err)
	}
	const fourth ports.RunID = "run-00000000000000000000000000000004"
	set, checked = f.prepareRecheck(t, fourth, true)
	outcome = ports.RunOutcome{Run: f.run.Binding, State: "completed", Product: &checked, ExpectedInputs: set.ExpectedInputs,
		ExpectedRevision: f.current(t).Revision}
	if _, err = f.SettleRecheck(f.ctx, outcome, observe); err != nil {
		t.Fatalf("matching approval and input were not reusable: %v", err)
	}
	ok := f.current(t)
	saved, err := receiptFromProduct(ok.Product)
	if err != nil || ok.Summary.State != "completed" || ok.Product.Run.RunID != fourth ||
		saved.State != receipt.State || saved.Run != receipt.Run || saved.Verified != receipt.Verified ||
		saved.Commit != receipt.Commit || !record.Equal(saved.Published, receipt.Published) || calls != 1 {
		t.Fatalf("recheck overwrote publication provenance: %+v %+v %v", ok.Summary, saved, err)
	}
	view, err := f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: third, RightRunID: fourth})
	if err != nil {
		t.Fatal(err)
	}
	for _, side := range []ports.RunCompareSide{view.Left, view.Right} {
		if side.State != "completed" || !record.Equal(side.ProductID, &c.Product.ID) || !record.Equal(side.Commit, &c.Commit) {
			t.Fatalf("successful recheck lost its published commit: %+v", side)
		}
	}
	view, err = f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: r2Run, RightRunID: fourth})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(view.Left.ProductID, &c.Product.ID) || !record.Equal(view.Left.Commit, &c.Commit) {
		t.Fatalf("producer lost its published commit: %+v", view.Left)
	}
	if missingEvent != "completion" {
		return
	}
	// An event appended after the producer's settlement cannot change its publication.
	blocked := receipt
	blocked.State, blocked.Published = "blocked", nil
	if err := f.write(f.ctx, func(tx *sql.Tx) error {
		_, err := f.event(f.ctx, tx, fixtureTask, &blocked.Run, "host_git_finalization", blocked)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err = f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: third, RightRunID: fourth})
	if err != nil {
		t.Fatal(err)
	}
	for _, side := range []ports.RunCompareSide{view.Left, view.Right} {
		if !record.Equal(side.ProductID, &c.Product.ID) || !record.Equal(side.Commit, &c.Commit) {
			t.Fatalf("late blocked receipt hid a historical publication: %+v", view)
		}
	}
	view, err = f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: r2Run, RightRunID: fourth})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(view.Left.ProductID, &c.Product.ID) || !record.Equal(view.Left.Commit, &c.Commit) {
		t.Fatalf("late blocked receipt hid the producer's publication: %+v", view.Left)
	}
	const fifth ports.RunID = "run-00000000000000000000000000000005"
	set, checked = f.prepareRecheck(t, fifth, true)
	outcome = ports.RunOutcome{Run: f.run.Binding, State: "completed", Product: &checked, ExpectedInputs: set.ExpectedInputs,
		ExpectedRevision: f.current(t).Revision}
	if _, err = f.SettleRecheck(f.ctx, outcome, observe); err != nil {
		t.Fatal(err)
	}
	view, err = f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: fourth, RightRunID: fifth})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(view.Left.ProductID, &c.Product.ID) || !record.Equal(view.Right.ProductID, &c.Product.ID) ||
		!record.Equal(view.Left.Commit, &c.Commit) || !record.Equal(view.Right.Commit, &c.Commit) {
		t.Fatalf("late blocked receipt changed the inherited publication: %+v", view)
	}
}

func TestNodePublicationResultWithSQLiteIdentity(t *testing.T) {
	for _, tc := range []struct{ recover, mismatch bool }{{false, false}, {true, false}, {false, true}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			f := newR2Fixture(t, true, nil)
			c, o := f.preparePublication(t, r2Run)
			node := ports.NodeBinding{Cluster: "synthetic", Node: "edge", Instance: "instance"}
			c.Run.Task.Node = &node
			o.Run = c.Run
			local := c.Run.Task.ID
			pg := c.Run
			pg.Task.ID = "public"
			pg.Task.LocalTaskID = &local
			ctx := record.WithClusterFence(f.ctx, ports.TaskLease{TaskID: pg.Task.ID}, pg)
			row, err := f.Run(f.ctx, r2Run)
			if err != nil {
				t.Fatal(err)
			}
			var stage map[string]json.RawMessage
			_ = json.Unmarshal(row.Stage, &stage)
			var result ports.ExecutionResult
			_ = json.Unmarshal(stage["execution_result"], &result)
			result.NodeInstance = node.Instance
			if tc.mismatch {
				result.NodeInstance = "stale-instance"
			}
			stage["execution_result"], _ = json.Marshal(result)
			raw, _ := json.Marshal(stage)
			if err = f.write(f.ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(f.ctx, "UPDATE tasks SET origin_kind='cluster_host_git',stage_json=? WHERE id=?", string(raw), local)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			effect := func(context.Context) (ports.GitPublication, error) {
				return ports.GitPublication{Candidate: c, State: ports.EffectApplied, RefHead: &c.Commit}, nil
			}
			if tc.recover {
				_, _ = f.PublishAndFinish(ctx, c, o, func(ctx context.Context) (ports.GitPublication, error) {
					p, _ := effect(ctx)
					return p, errors.New("synthetic lost settlement")
				})
			}
			if _, err = f.PublishAndFinish(ctx, c, o, effect); err != nil {
				t.Fatal(err)
			}
			row, err = f.Run(f.ctx, r2Run)
			if err != nil || strings.Contains(string(row.Stage), "Published work") == tc.mismatch {
				t.Fatalf("lost node result: %s %v", row.Stage, err)
			}
		})
	}
}
