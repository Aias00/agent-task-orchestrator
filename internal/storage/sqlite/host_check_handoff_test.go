package sqlite

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestHostCheckHandoffLedger(t *testing.T) {
	t.Run("persistent settlement and continuation", func(t *testing.T) {
		f, offer, host, authority, request := hostCheckFixture(t)
		ctx := f.ctx
		require := func(err error, code ports.ErrorCode) {
			t.Helper()
			if !record.Is(err, code) {
				t.Fatalf("wanted %s, got %v", code, err)
			}
		}

		unbound := request
		unbound.Plan.Dispatch.ID++
		_, err := f.OpenHostCheckHandoff(ctx, offer, unbound)
		require(err, ports.ErrBindingChanged)
		wrongAttempt := request
		wrongAttempt.Plan.Attempt++
		_, err = f.OpenHostCheckHandoff(ctx, offer, wrongAttempt)
		require(err, ports.ErrBindingChanged)
		changedArgv := request
		changedArgv.Plan.Commands = []ports.HostCheckCommand{{Criterion: "check", Argv: []string{"fixture", "--unapproved"}}}
		_, err = f.OpenHostCheckHandoff(ctx, offer, changedArgv)
		require(err, ports.ErrInvalidEvidence)
		stale := request
		stale.ExpectedRevision--
		_, err = f.OpenHostCheckHandoff(ctx, offer, stale)
		require(err, ports.ErrBusy)
		if view, err := f.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: fixtureTask}); err != nil || view.State != ports.HostHandoffUnknown {
			t.Fatalf("failed opening leaked a handoff: %+v, %v", view, err)
		}

		opened := openHostCheckFixture(t, f, offer, request)
		ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: opened.Open.ID}
		oldRun, err := f.Run(ctx, r2Run)
		if err != nil || oldRun.State != ports.RunSettled || oldRun.Reason == nil || *oldRun.Reason != ports.ErrHostCheckHandoffPending {
			t.Fatalf("origin was not parked: %+v, %v", oldRun, err)
		}
		prep := handoffPreparation(t, f)
		_, err = f.PrepareRun(ctx, prep)
		require(err, ports.ErrHostCheckHandoffPending)
		if replay, err := f.OpenHostCheckHandoff(ctx, offer, request); err != nil || replay.Open.ID != ref.Open {
			t.Fatalf("offer replay: %+v, %v", replay, err)
		}
		altered := request
		altered.Plan.Candidate.SourceSHA = contract.SHA256([]byte("different source"))
		_, err = f.OpenHostCheckHandoff(ctx, offer, altered)
		require(err, ports.ErrRequestConflict)

		claim := ports.HostCheckClaim{Key: "claim", PlanSHA: opened.PlanSHA, TTL: time.Minute, Probe: hostProbe(ports.ObservationWitnessed)}
		wrongHost := host
		wrongHost.Identity.Node.Instance = "wrong-instance"
		_, _, err = f.ClaimHostCheckHandoff(ctx, wrongHost, ref, claim)
		require(err, ports.ErrForbidden)
		wrongCapability := host
		wrongCapability.Capabilities = nil
		_, _, err = f.ClaimHostCheckHandoff(ctx, wrongCapability, ref, claim)
		require(err, ports.ErrForbidden)
		wrongPlan := claim
		wrongPlan.PlanSHA = contract.SHA256([]byte("foreign plan"))
		_, _, err = f.ClaimHostCheckHandoff(ctx, host, ref, wrongPlan)
		require(err, ports.ErrBindingChanged)

		type claimResult struct {
			lease ports.HostCheckLease
			fresh bool
			err   error
		}
		other := reopenHostCheckFixture(t, f, false)
		results := make(chan claimResult, 2)
		for _, db := range []*Local{f.Local, other} {
			go func() {
				lease, fresh, err := db.ClaimHostCheckHandoff(ctx, host, ref, claim)
				results <- claimResult{lease, fresh, err}
			}()
		}
		first, second := <-results, <-results
		if first.err != nil || second.err != nil || first.fresh == second.fresh || first.lease.Event.ID != second.lease.Event.ID {
			t.Fatalf("claim allocated multiple executions: %+v, %+v", first, second)
		}
		lease := first.lease
		conflictClaim := claim
		conflictClaim.TTL++
		_, _, err = f.ClaimHostCheckHandoff(ctx, host, ref, conflictClaim)
		require(err, ports.ErrRequestConflict)
		conflictClaim.Key = "second-claim"
		_, _, err = f.ClaimHostCheckHandoff(ctx, host, ref, conflictClaim)
		require(err, ports.ErrBusy)

		report := handoffReport(opened, lease)
		wrongProduct := report
		wrongProduct.Candidate.Tree = ports.GitOID(strings.Repeat("9", 40))
		_, err = f.RecordHostCheckReceipt(ctx, host, ref, wrongProduct)
		require(err, ports.ErrBindingChanged)
		falsePass := report
		falsePass.Commands = append([]ports.HostCheckCommandResult(nil), report.Commands...)
		falsePass.Commands[0].Result = ports.HostCheckPassed
		_, err = f.RecordHostCheckReceipt(ctx, host, ref, falsePass)
		require(err, ports.ErrInvalidEvidence)
		receipt, err := f.RecordHostCheckReceipt(ctx, host, ref, report)
		if err != nil || receipt.Digest == "" || receipt.Report.Commands[0].Assertions[0].Result != ports.HostCheckFailed {
			t.Fatalf("failure evidence was lost: %+v, %v", receipt, err)
		}
		_, err = other.RecordHostCheckReceipt(ctx, host, ref, falsePass)
		require(err, ports.ErrRequestConflict)
		if got, err := other.RecordHostCheckReceipt(ctx, host, ref, report); err != nil || got.Event.ID != receipt.Event.ID || got.Digest != receipt.Digest {
			t.Fatalf("receipt replay: %+v, %v", got, err)
		}
		unknownReceipt := ports.HostCheckImport{Key: "import", Receipt: receipt.Event.ID + 1, Digest: receipt.Digest}
		_, err = other.ImportHostCheckReceipt(ctx, authority, ref, unknownReceipt)
		require(err, ports.ErrBindingChanged)
		wrongTask := ref
		wrongTask.Task = "task-99999999999999999999999999999999"
		_, err = other.ImportHostCheckReceipt(ctx, authority, wrongTask, unknownReceipt)
		require(err, ports.ErrNotFound)

		importReq := ports.HostCheckImport{Key: "import", Receipt: receipt.Event.ID, Digest: receipt.Digest}
		failHostCheckTransition(t, f, hostCheckImported, func() error {
			_, err := other.ImportHostCheckReceipt(ctx, authority, ref, importReq)
			return err
		})
		if rows, err := f.StoredInputs(ctx, fixtureTask); err != nil || len(rows) != 0 {
			t.Fatalf("failed import leaked input: %+v, %v", rows, err)
		}
		imported, err := other.ImportHostCheckReceipt(ctx, authority, ref, importReq)
		if err != nil || imported.Revision != 1 || imported.Receipt != receipt.Event.ID {
			t.Fatalf("import: %+v, %v", imported, err)
		}
		if got, err := f.ImportHostCheckReceipt(ctx, authority, ref, importReq); err != nil || got.Event.ID != imported.Event.ID || got.InputID != imported.InputID {
			t.Fatalf("import replay: %+v, %v", got, err)
		}
		importReq.Key = "another-import"
		_, err = f.ImportHostCheckReceipt(ctx, authority, ref, importReq)
		require(err, ports.ErrRequestConflict)

		prep = handoffPreparation(t, f)
		_, err = f.PrepareRun(ctx, prep)
		require(err, ports.ErrHostCheckHandoffPending)
		resume := ports.HostCheckResume{Key: "continue", Input: imported.Event.ID, Candidate: request.Plan.Candidate}
		drifted := resume
		drifted.Candidate.Head = ports.GitOID(strings.Repeat("9", 40))
		_, err = f.PrepareHostCheckContinuation(ctx, authority, ref, drifted, prep)
		require(err, ports.ErrBindingChanged)
		failHostCheckTransition(t, f, hostCheckContinued, func() error {
			_, err := other.PrepareHostCheckContinuation(ctx, authority, ref, resume, prep)
			return err
		})
		if active, err := f.ActiveRunID(ctx, fixtureTask); err != nil || active == nil || *active != r2Run {
			t.Fatalf("failed continuation moved active run: %v, %v", active, err)
		}
		continuation, err := other.PrepareHostCheckContinuation(ctx, authority, ref, resume, prep)
		if err != nil || continuation.Binding.RunID != r2Next || continuation.Kind != ports.RunResume {
			t.Fatalf("continuation: %+v, %v", continuation, err)
		}
		if got, err := f.PrepareHostCheckContinuation(ctx, authority, ref, resume, prep); err != nil || got.Binding.RunID != r2Next {
			t.Fatalf("continuation replay: %+v, %v", got, err)
		}
		another := prep
		another.RunID = "run-00000000000000000000000000000003"
		_, err = f.PrepareHostCheckContinuation(ctx, authority, ref, resume, another)
		require(err, ports.ErrRequestConflict)
		f.claim(t, r2Next)
		snapshot, err := f.FreezeInputs(ctx, f.run.Binding)
		if err != nil || len(snapshot.Records) != 1 || snapshot.Records[0].ID != imported.InputID ||
			snapshot.Records[0].SourceRef == nil || snapshot.Records[0].SourceRef.Checksum != string(receipt.Digest) {
			t.Fatalf("worker did not receive the imported input: %+v, %v", snapshot, err)
		}
		if got, err := reopenHostCheckFixture(t, f, true).ReadHostCheckHandoff(ctx, ref); err != nil || got.State != ports.HostHandoffContinued ||
			got.PlanSHA != opened.PlanSHA || len(got.Leases) != 1 || got.Receipt.Digest != receipt.Digest ||
			got.Input.InputID != imported.InputID || got.Continuation.Run != r2Next {
			t.Fatalf("handoff evidence lost after reopen: %+v, %v", got, err)
		}
	})

	t.Run("expired claims and input drift", func(t *testing.T) {
		f, offer, host, authority, request := hostCheckFixture(t)
		opened := openHostCheckFixture(t, f, offer, request)
		ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: opened.Open.ID}
		ctx := f.ctx
		claim := ports.HostCheckClaim{Key: "expired", PlanSHA: opened.PlanSHA, TTL: time.Nanosecond, Probe: hostProbe(ports.ObservationWitnessed)}
		expired, fresh, err := f.ClaimHostCheckHandoff(ctx, host, ref, claim)
		if err != nil || !fresh {
			t.Fatalf("claim: %+v, %v", expired, err)
		}
		if got, err := f.ReadHostCheckHandoff(ctx, ref); err != nil || got.State != ports.HostHandoffExpired {
			t.Fatalf("expiry: %+v, %v", got, err)
		}
		claim.Key, claim.TTL = "reconciled", time.Minute
		if _, _, err := f.ClaimHostCheckHandoff(ctx, host, ref, claim); !record.Is(err, ports.ErrExecutionUnknown) {
			t.Fatalf("expiry granted an automatic second execution: %v", err)
		}
		claim.Replaces = expired.Event.ID
		claim.RecoverySHA = contract.SHA256([]byte("synthetic prior execution reconciliation"))
		lease, fresh, err := f.ClaimHostCheckHandoff(ctx, host, ref, claim)
		if err != nil || !fresh || lease.Event.ID == expired.Event.ID {
			t.Fatalf("explicit replacement: %+v, %v", lease, err)
		}
		if _, err := f.RecordHostCheckReceipt(ctx, host, ref, handoffReport(opened, expired)); !record.Is(err, ports.ErrLeaseLost) {
			t.Fatalf("stale executor committed: %v", err)
		}
		receipt, err := f.RecordHostCheckReceipt(ctx, host, ref, handoffReport(opened, lease))
		if err != nil {
			t.Fatal(err)
		}
		key := ports.RequestKey("intervening-input")
		if _, err = f.AppendInput(ctx, request.Run.Task, "operator", ports.OriginCLI, ports.InputAddRequest{
			Mutation: ports.Mutation{Key: &key}, Text: "New input",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err = f.ImportHostCheckReceipt(ctx, authority, ref, ports.HostCheckImport{Key: "import", Receipt: receipt.Event.ID, Digest: receipt.Digest}); !record.Is(err, ports.ErrInputPending) {
			t.Fatalf("stale result was imported: %v", err)
		}
		got, err := f.ReadHostCheckHandoff(ctx, ref)
		if err != nil || got.State != ports.HostHandoffReceived || len(got.Leases) != 2 ||
			got.Leases[0].Event.ID != expired.Event.ID || got.Receipt.Event.ID != receipt.Event.ID || got.Input != nil ||
			got.StoredInput == nil || *got.StoredInput != 1 {
			t.Fatalf("lease history or receipt changed: %+v, %v", got, err)
		}
	})

	t.Run("historical resume cannot settle a new continuation", func(t *testing.T) {
		f := newR2Fixture(t, false, nil)
		ctx := f.ctx
		f.claim(t, r2Run)
		id := f.task.Summary.Task.ID
		priorRequest := &ports.RequestIntent{Caller: ports.Caller{Authority: ports.LocalAuthority, Principal: "operator"},
			Operation: ports.OpResume, Key: "prior-resume", Digest: contract.SHA256([]byte("prior resume")), TaskID: &id}
		currentRun := ports.RunID("run-00000000000000000000000000000003")
		for _, run := range []struct {
			id      ports.RunID
			request *ports.RequestIntent
		}{{r2Next, priorRequest}, {currentRun, nil}} {
			prep := handoffPreparation(t, f)
			if _, err := f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: prep.ExpectedRowRevision, State: "blocked"}); err != nil {
				t.Fatal(err)
			}
			prep = handoffPreparation(t, f)
			prep.RunID, prep.Request = run.id, run.request
			if _, err := f.PrepareRun(ctx, prep); err != nil {
				t.Fatal(err)
			}
			f.claim(t, run.id)
		}
		offer, host, authority, request := hostCheckOffer(t, f)
		opened := openHostCheckFixture(t, f, offer, request)
		ref := ports.HostCheckHandoffRef{Task: id, Open: opened.Open.ID}
		lease, _, err := f.ClaimHostCheckHandoff(ctx, host, ref, ports.HostCheckClaim{
			Key: "claim", PlanSHA: opened.PlanSHA, TTL: time.Minute, Probe: hostProbe(ports.ObservationWitnessed),
		})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := f.RecordHostCheckReceipt(ctx, host, ref, handoffReport(opened, lease))
		if err != nil {
			t.Fatal(err)
		}
		imported, err := f.ImportHostCheckReceipt(ctx, authority, ref, ports.HostCheckImport{Key: "import", Receipt: receipt.Event.ID, Digest: receipt.Digest})
		if err != nil {
			t.Fatal(err)
		}
		prep := handoffPreparation(t, f)
		prep.Request = priorRequest
		resume := ports.HostCheckResume{Key: "continue", Input: imported.Event.ID, Candidate: request.Plan.Candidate}
		if _, err := f.PrepareHostCheckContinuation(ctx, authority, ref, resume, prep); !record.Is(err, ports.ErrRequestConflict) {
			t.Fatalf("historical resume settled the new handoff: %v", err)
		}
		if got, err := f.ReadHostCheckHandoff(ctx, ref); err != nil || got.State != ports.HostHandoffImported || got.Continuation != nil {
			t.Fatalf("handoff did not remain ready for continuation: %+v, %v", got, err)
		}
	})

	t.Run("explicit upgrade preserves legacy checks", func(t *testing.T) {
		f := newR2Fixture(t, false, nil)
		f.claim(t, r2Run)
		checks, _ := f.openChecks(t)
		if err := f.SaveChecks(f.ctx, checks); err != nil {
			t.Fatal(err)
		}
		if _, err := f.CommitDrain(f.ctx, "fixture-operator", ports.Drain); err != nil {
			t.Fatal(err)
		}
		if _, err := f.writer.ExecContext(f.ctx, `DROP INDEX idx_host_check_open_key;
			DROP INDEX idx_host_check_claim_key; DROP INDEX idx_host_check_settlement; PRAGMA user_version=7`); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenLocal(f.ctx, f.path, fixtureCodec{}, f.instance, true); !record.Is(err, ports.ErrLocalSchemaMismatch) {
			t.Fatalf("schema opened without explicit migration: %v", err)
		}
		if v, err := MigrateLocal(f.ctx, f.path, ports.NotificationUpgrade); err != nil || v != ports.LocalSchemaVersion {
			t.Fatalf("migrate schema 7: %d, %v", v, err)
		}
		db := reopenHostCheckFixture(t, f, true)
		history, err := db.CheckHistory(f.ctx, fixtureTask)
		if err != nil || len(history) != 1 || history[0].Proof.ReceiptID != checks.Receipts[0].Proof.ReceiptID {
			t.Fatalf("legacy checks changed: %+v, %v", history, err)
		}
		if got, err := db.ReadHostCheckHandoff(f.ctx, ports.HostCheckHandoffRef{Task: fixtureTask}); err != nil || got.State != ports.HostHandoffUnknown || got.Receipt != nil {
			t.Fatalf("legacy task gained a handoff: %+v, %v", got, err)
		}
	})
}

func hostCheckFixture(t *testing.T) (r2Fixture, ports.HostCheckActor, ports.HostCheckActor, ports.HostCheckActor, ports.HostCheckHandoffOpen) {
	t.Helper()
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	offer, host, authority, request := hostCheckOffer(t, f)
	return f, offer, host, authority, request
}

func hostCheckOffer(t *testing.T, f r2Fixture) (ports.HostCheckActor, ports.HostCheckActor, ports.HostCheckActor, ports.HostCheckHandoffOpen) {
	t.Helper()
	run := f.run.Binding
	snap, err := f.FreezeInputs(f.ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	digest := contract.SHA256([]byte("fixture dispatch"))
	worker, err := f.OpenDispatch(f.ctx, ports.DispatchIntent{Run: run, SpecSHA: f.task.Spec.Digest, Inputs: snap,
		CriteriaSHA: digest, ContractViewSHA: digest, PromptSHA: digest})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ResolveDispatch(f.ctx, worker, ports.EffectApplied, nil); err != nil {
		t.Fatal(err)
	}
	local := ports.NodeBinding{Instance: f.instance}
	remote := ports.NodeBinding{Cluster: "synthetic", Node: "host", Instance: "host-receiver"}
	offer := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: "worker", Role: ports.ProcessWorker, Node: local},
		Capabilities: []ports.CapabilityName{ports.CapabilityOfferHostCheck}}
	host := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: "checker", Role: ports.ProcessCheck, Node: remote},
		Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck}}
	authority := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: "authority", Role: ports.ProcessExecutor, Node: local},
		Capabilities: []ports.CapabilityName{ports.CapabilityImportHostCheck, ports.CapabilityResumeHostCheck}}
	current, err := f.Task(f.ctx, fixtureTask)
	if err != nil {
		t.Fatal(err)
	}
	return offer, host, authority, ports.HostCheckHandoffOpen{Run: run, ExpectedRevision: current.Revision, Plan: ports.HostCheckPlan{
		Version: ports.HostCheckHandoffVersion, Key: "open", Dispatch: worker.Ref, Attempt: run.Attempt, Spec: f.task.Spec.Digest,
		InputSHA: snap.Digest, InputRevision: snap.Revision,
		Candidate: ports.HostCheckCandidate{Base: f.task.Spec.Base, Head: ports.GitOID(strings.Repeat("2", 40)),
			Tree: ports.GitOID(strings.Repeat("3", 40)), PatchSHA: contract.SHA256([]byte("patch fixture"))},
		WorkerProbe: hostProbe(ports.ObservationUnavailable),
		Commands:    []ports.HostCheckCommand{{Criterion: "check", Argv: []string{"fixture", "--literal"}}},
		Offer:       ports.HostCheckRequirement{Capability: ports.CapabilityOfferHostCheck, Executor: offer.Identity},
		Execute:     ports.HostCheckRequirement{Capability: ports.CapabilityExecuteHostCheck, Executor: host.Identity},
		Import:      ports.HostCheckRequirement{Capability: ports.CapabilityImportHostCheck, Executor: authority.Identity},
		Resume:      ports.HostCheckRequirement{Capability: ports.CapabilityResumeHostCheck, Executor: authority.Identity},
	}}
}

func openHostCheckFixture(t *testing.T, f r2Fixture, offer ports.HostCheckActor, request ports.HostCheckHandoffOpen) ports.HostCheckHandoff {
	t.Helper()
	got, err := f.OpenHostCheckHandoff(f.ctx, offer, request)
	if err != nil || got.State != ports.HostHandoffPending || got.Open == nil || got.Open.RunID == nil || *got.Open.RunID != request.Run.RunID {
		t.Fatalf("open handoff: %+v, %v", got, err)
	}
	return got
}

func hostProbe(state ports.Observation) ports.HostCheckProbe {
	return ports.HostCheckProbe{At: time.Now().UTC(), Digest: contract.SHA256([]byte("synthetic probe")), State: state}
}

func handoffReport(opened ports.HostCheckHandoff, lease ports.HostCheckLease) ports.HostCheckReport {
	exit := 1
	artifact := ports.HostCheckObjectRef{ID: "binary", Node: lease.Executor.Node, SHA256: contract.SHA256([]byte("binary fixture"))}
	log := ports.HostCheckObjectRef{ID: "test-log", Node: lease.Executor.Node, SHA256: contract.SHA256([]byte("log fixture"))}
	return ports.HostCheckReport{Key: "terminal", Lease: lease.Event.ID, PlanSHA: opened.PlanSHA, Candidate: opened.Plan.Candidate,
		StartedAt: lease.ClaimedAt, FinishedAt: time.Now().UTC(), Commands: []ports.HostCheckCommandResult{{
			Result: ports.HostCheckFailed, ExitCode: &exit, BuildArgs: [][]string{{"go", "test", "-race"}},
			Artifacts: []ports.HostCheckObjectRef{artifact}, Logs: []ports.HostCheckObjectRef{log},
			Cases:      []ports.HostCheckFinding{{ID: "TestFeature", Result: ports.HostCheckPassed}, {ID: "TestUnavailable", Result: ports.HostCheckSkipped}},
			Assertions: []ports.HostCheckFinding{{ID: "business condition", Result: ports.HostCheckFailed}},
		}}}
}

func handoffPreparation(t *testing.T, f r2Fixture) ports.RunPreparation {
	t.Helper()
	row, err := f.Task(f.ctx, fixtureTask)
	if err != nil {
		t.Fatal(err)
	}
	return ports.RunPreparation{RunID: r2Next, Kind: ports.RunResume, Task: row.Summary.Task, Frozen: row.Spec, ExpectedRowRevision: row.Revision}
}

func reopenHostCheckFixture(t *testing.T, f r2Fixture, readonly bool) *Local {
	t.Helper()
	db, err := OpenLocal(f.ctx, f.path, fixtureCodec{}, f.instance, readonly, f.inspector)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func failHostCheckTransition(t *testing.T, f r2Fixture, kind string, action func() error) {
	t.Helper()
	if err := f.write(f.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, `CREATE TRIGGER fail_handoff BEFORE INSERT ON events WHEN NEW.kind='`+kind+`'
			BEGIN SELECT RAISE(ABORT, 'fixture fault'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := action(); !record.Is(err, ports.ErrStateCorrupt) {
		t.Fatalf("expected injected %s failure, got %v", kind, err)
	}
	if _, err := f.writer.ExecContext(f.ctx, "DROP TRIGGER fail_handoff"); err != nil {
		t.Fatal(err)
	}
}
