package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestHostCheckReceiptAndResume(t *testing.T) {
	requireGitIntegration(t)
	for _, scenario := range []string{"passed", "failed", "changed", "equivalent", "input changed"} {
		t.Run(scenario, func(t *testing.T) { testHostCheckReceiptAndResume(t, scenario, false) })
	}
}

func testHostCheckReceiptAndResume(t *testing.T, scenario string, operatorSurface bool) {
	r := newReviewRegression(t, nil, nil, func(w map[string]any) {
		w["max_attempts"] = 1
		w["acceptance"] = []map[string]any{
			{"id": "behavior", "kind": "command", "description": "business check", "checks": [][]string{{"/bin/sh", "-c", "test \"$(cat signal)\" = good"}}},
			{"id": "baseline", "kind": "command", "description": "baseline check", "checks": [][]string{{"/bin/sh", "-c", "test -f README.md"}}},
		}
		if scenario == "manual" {
			w["acceptance"] = append(w["acceptance"].([]map[string]any), map[string]any{"id": "manual", "kind": "manual", "description": "PRIVATE_FIXTURE"})
		}
	})
	repo := r.engine.Products.(ports.HostCheckCandidateObserver)
	r.app.Products, r.app.Worktrees = r.engine.Products, r.engine.Worktrees
	git := fixtureGit(t, r.localFixture)
	wt := *r.prep.Worktree
	signal := filepath.Join(wt.Path, "signal")
	content := "good\n"
	if scenario == "failed" || scenario == "changed" {
		content = "bad\n"
	}
	must(t, os.WriteFile(signal, []byte(content), 0600))
	git(wt.Path, "add", "signal")
	git(wt.Path, "commit", "-m", "worker product")
	candidate, err := repo.ObserveHostCheckCandidate(r.ctx, wt)
	must(t, err)
	if operatorSurface {
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	}
	b := r.claim(t, taskOne, runOne)
	b.Attempt = 1
	snapshot, err := r.store.FreezeInputs(r.ctx, b)
	must(t, err)
	spec := r.prep.Frozen
	digest := contract.SHA256([]byte("worker dispatch fixture"))
	dispatch, err := r.store.OpenDispatch(r.ctx, ports.DispatchIntent{Run: b, SpecSHA: spec.Digest, Inputs: snapshot,
		CriteriaSHA: digest, ContractViewSHA: digest, PromptSHA: digest})
	must(t, err)
	must(t, r.store.ResolveDispatch(r.ctx, dispatch, ports.EffectApplied, nil))
	origin, err := r.store.Task(r.ctx, taskOne)
	must(t, err)

	local, checkNode := ports.NodeBinding{Instance: "synthetic"}, ports.NodeBinding{Cluster: "fixture", Node: "check", Instance: "fixture-host"}
	worker := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: "worker", Role: ports.ProcessWorker, Node: local}, Capabilities: []ports.CapabilityName{ports.CapabilityOfferHostCheck}}
	checker := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: "checker", Role: ports.ProcessCheck, Node: checkNode}, Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck}}
	owner := ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: "authority", Role: ports.ProcessExecutor, Node: local}, Capabilities: []ports.CapabilityName{ports.CapabilityImportHostCheck, ports.CapabilityResumeHostCheck}}
	profile := ports.HostCheckEnvironment{OS: goruntime.GOOS, Arch: goruntime.GOARCH, Toolchain: contract.SHA256([]byte("/bin/sh and local fixture utilities"))}
	commands := []ports.HostCheckCommand{
		{Criterion: "behavior", Argv: spec.Contract.Acceptance[0].Checks[0], Cases: []string{"TestBusiness"}, Assertions: []string{"signal is good"}, Artifacts: []string{"behavior-proof"}},
		{Criterion: "baseline", Argv: spec.Contract.Acceptance[1].Checks[0], Artifacts: []string{"baseline-proof"}},
	}
	plan := ports.HostCheckPlan{Version: ports.HostCheckHandoffVersion, Key: "offer", Dispatch: dispatch.Ref, Attempt: b.Attempt,
		Spec: spec.Digest, InputRevision: snapshot.Revision, InputSHA: snapshot.Digest, Candidate: candidate, Environment: &profile,
		WorkerProbe: ports.HostCheckProbe{State: ports.ObservationUnavailable, At: time.Now(), Digest: digest},
		Commands:    commands, Offer: ports.HostCheckRequirement{Capability: ports.CapabilityOfferHostCheck, Executor: worker.Identity},
		Execute: ports.HostCheckRequirement{Capability: ports.CapabilityExecuteHostCheck, Executor: checker.Identity},
		Import:  ports.HostCheckRequirement{Capability: ports.CapabilityImportHostCheck, Executor: owner.Identity},
		Resume:  ports.HostCheckRequirement{Capability: ports.CapabilityResumeHostCheck, Executor: owner.Identity}}
	handoff, err := r.store.OpenHostCheckHandoff(r.ctx, worker, ports.HostCheckHandoffOpen{Run: b, ExpectedRevision: origin.Revision, Plan: plan})
	must(t, err)
	ref := ports.HostCheckHandoffRef{Task: taskOne, Open: handoff.Open.ID}
	if operatorSurface {
		assertHostOperatorSurface(t, r, runOne, "waiting_host", ports.ResponsibleExecutionHost, "", "")
		notices, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(notices) != 1 || notices[0].Kind != ports.NoticeFailure || !strings.Contains(notices[0].Body, "successful host loopback probe") ||
			!strings.Contains(notices[0].Body, "Last progress: handoff_opened") || strings.Contains(notices[0].Body, "Assigned node:") {
			t.Fatalf("incorrect handoff notice: %+v", notices)
		}
	}
	var out, stderr bytes.Buffer
	code := cli.Run(r.ctx, cli.Options{Gateway: r.gw, Out: &out, Err: &stderr}, []string{"resume", string(taskOne)})
	if code == 0 {
		t.Fatalf("CLI resumed without a receipt: %s", out.String())
	}
	reply := decode[envelope.Result](t, out.Bytes())
	requireReply(t, reply, ports.ErrHostCheckHandoffPending)
	if !strings.Contains(reply.Error.Message, "authorized host receipt") {
		t.Fatalf("missing resume diagnostics: %+v", reply.Error)
	}
	lease, fresh, err := r.store.ClaimHostCheckHandoff(r.ctx, checker, ref, ports.HostCheckClaim{Key: "claim", PlanSHA: handoff.PlanSHA,
		Probe: ports.HostCheckProbe{State: ports.ObservationWitnessed, At: time.Now(), Digest: digest}, TTL: time.Minute})
	must(t, err)
	if !fresh {
		t.Fatal("initial claim should be fresh")
	}
	if operatorSurface {
		assertHostOperatorSurface(t, r, runOne, "host_check_claimed", ports.ResponsibleExecutionHost, "check", "")
	}
	result := executeHostCheckFixture(t, r.ctx, wt, commands, checkNode)
	report := ports.HostCheckReport{Key: "result", Lease: lease.Event.ID, PlanSHA: handoff.PlanSHA,
		Candidate: candidate, Environment: &profile, InputRevision: &snapshot.Revision, InputSHA: snapshot.Digest,
		StartedAt: lease.ClaimedAt, FinishedAt: time.Now(), Commands: result}
	if scenario == "equivalent" {
		git(wt.Path, "commit", "--allow-empty", "-m", "same source, different commit")
		report.Candidate, err = repo.ObserveHostCheckCandidate(r.ctx, wt)
		must(t, err)
		_, err = r.store.RecordHostCheckReceipt(r.ctx, checker, ref, report)
		requireCode(t, err, ports.ErrBindingChanged)
		report.Commands = executeHostCheckFixture(t, r.ctx, wt, commands, checkNode)
		report.Equivalence = &ports.HostCheckEquivalence{Planned: candidate, Artifacts: [][]ports.HostCheckObjectRef{result[0].Artifacts, result[1].Artifacts}}
	}
	wrong := report
	unfit := profile
	unfit.Arch += "-mismatch"
	wrong.Environment = &unfit
	_, err = r.store.RecordHostCheckReceipt(r.ctx, checker, ref, wrong)
	requireCode(t, err, ports.ErrBindingChanged)
	wrong = report
	wrong.InputRevision = pointer(snapshot.Revision + 1)
	_, err = r.store.RecordHostCheckReceipt(r.ctx, checker, ref, wrong)
	requireCode(t, err, ports.ErrBindingChanged)
	if result[0].Result == ports.HostCheckPassed {
		wrong = report
		wrong.Commands = append([]ports.HostCheckCommandResult(nil), report.Commands...)
		wrong.Commands[0].Cases = nil
		_, err = r.store.RecordHostCheckReceipt(r.ctx, checker, ref, wrong)
		requireCode(t, err, ports.ErrInvalidEvidence)
	}
	receipt, err := r.store.RecordHostCheckReceipt(r.ctx, checker, ref, report)
	must(t, err)
	if operatorSurface {
		assertHostOperatorSurface(t, r, runOne, "importing_host_receipt", ports.ResponsibleController, "", "failed")
	}
	if scenario == "input changed" {
		testHostCheckChangedInput(t, r, ref, owner)
		return
	}
	if scenario == "changed" {
		must(t, os.WriteFile(signal, []byte("good\n"), 0600))
	}
	r.app.Launcher = hostFixtureLauncher{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
		return ports.LaunchReceipt{State: ports.EffectUnknown}, nil
	}}
	read := func(_ context.Context, object ports.HostCheckObjectRef) ([]byte, error) {
		return []byte(object.ID + "\n"), nil
	}
	_, err = r.app.ContinueHostCheck(r.ctx, ref, owner, owner, func(context.Context, ports.HostCheckObjectRef) ([]byte, error) {
		return []byte("corrupted"), nil
	})
	requireCode(t, err, ports.ErrInvalidEvidence)
	inputs, err := r.store.StoredInputs(r.ctx, taskOne)
	must(t, err)
	if len(inputs) != 0 {
		t.Fatal("tampered object was imported")
	}
	_, err = r.app.ContinueHostCheck(r.ctx, ref, owner, owner, read)
	requireCode(t, err, ports.ErrRequestUnresolved)
	parked, err := r.store.ReadHostCheckHandoff(r.ctx, ref)
	must(t, err)
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if parked.Continuation == nil || parked.Input == nil || parked.Input.Receipt != receipt.Event.ID || row.Product != nil || r.workerCalls != 0 {
		t.Fatalf("receipt should prepare exactly one continuation before product approval: %+v", parked)
	}
	if operatorSurface {
		assertHostOperatorSurface(t, r, parked.Continuation.Run, "worker_reconciliation", ports.ResponsibleWorker, "", "failed")
	}
	assessment := parked.Continuation.Assessment
	if assessment.Applicable != (scenario != "changed") || (scenario == "failed" || scenario == "changed") &&
		(len(assessment.FailedCases) != 1 || len(assessment.FailedAssertions) != 1 || len(assessment.Rerun) == 0) {
		t.Fatalf("unexpected receipt applicability: %+v", assessment)
	}
	if scenario == "changed" && (assessment.Observed.Tree != "" || assessment.Observed.SourceSHA == assessment.Expected.SourceSHA || len(assessment.Rerun) != 2) {
		t.Fatalf("dirty candidate was not retained with its rerun scope: %+v", assessment)
	}

	restarted, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "synthetic", false, r.process)
	must(t, err)
	defer restarted.Close()
	r.app.Rows, r.app.Runs, r.app.Material, r.queries.Store = restarted, restarted, restarted, restarted
	r.engine.Rows, r.engine.Runs, r.engine.Material, r.engine.Verify, r.engine.Proof = restarted, restarted, restarted, restarted, restarted
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if req.Dispatch.Run.RunID != parked.Continuation.Run || req.Dispatch.Run.Task.ID != taskOne || req.Dispatch.Inputs.Revision != parked.Input.Revision ||
			!strings.Contains(req.Prompt, "Reconcile the host receipt") || !strings.Contains(req.Prompt, string(receipt.Digest)) ||
			(scenario == "changed" || scenario == "failed") && !strings.Contains(req.Prompt, "signal is good") {
			t.Errorf("wrong reconciliation dispatch: %+v", req.Dispatch)
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	var localCommands []string
	r.engine.Checks = verification.Checks{Tx: restarted, Tasks: restarted, Products: r.engine.Products, Env: []string{"PATH=/usr/bin:/bin"},
		Exec: fixtureExec(func(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
			localCommands = append(localCommands, req.Argv[2])
			return (platform.Executor{}).Run(ctx, req, hooks)
		})}
	r.process.children = platform.Inspector{}
	var launches atomic.Int32
	r.app.Launcher = hostFixtureLauncher{launch: func(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		run, err := restarted.Run(ctx, prep.RunID)
		if err != nil {
			return ports.LaunchReceipt{}, err
		}
		identity, err := r.process.Identify(ctx, os.Getpid())
		if err != nil {
			return ports.LaunchReceipt{}, err
		}
		prep.LaunchToken = contract.SHA256([]byte("launch reservation fixture"))
		if err = restarted.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: run.Binding, Spec: prep.Frozen.Digest, Token: prep.LaunchToken, Launcher: identity}); err != nil {
			return ports.LaunchReceipt{State: ports.EffectUnknown}, err
		}
		launches.Add(1)
		if err := restarted.MarkRunStarted(ctx, ports.RunClaim{TaskID: prep.Task.ID, RunID: prep.RunID, Identity: identity, LaunchToken: prep.LaunchToken}); err != nil {
			t.Errorf("mark continuation started: %v", err)
			return ports.LaunchReceipt{}, err
		}
		err = r.engine.Execute(ctx, prep)
		if err != nil {
			t.Errorf("execute continuation: %v", err)
		}
		return ports.LaunchReceipt{State: ports.EffectApplied}, err
	}, observer: &runtime.Launcher{Rows: restarted, Runs: restarted, Inspector: r.process}}
	var callers sync.WaitGroup
	for range 2 {
		callers.Go(func() {
			got, err := r.app.ContinueHostCheck(r.ctx, ref, owner, owner, nil)
			if err != nil && contract.PublicError(err).Code != ports.ErrRequestUnresolved {
				t.Errorf("concurrent continuation returned an unexpected error: %v", err)
			}
			if err == nil && (got.RunID == nil || *got.RunID != parked.Continuation.Run) {
				t.Errorf("unexpected continuation receipt: %+v", got)
			}
		})
	}
	callers.Wait()
	last, err := r.app.ContinueHostCheck(r.ctx, ref, owner, owner, nil)
	must(t, err)
	if last.RunID == nil || *last.RunID != parked.Continuation.Run || launches.Load() != 1 || r.workerCalls != 1 {
		t.Fatalf("continuation replay started more than once: %+v launches=%d workers=%d", last, launches.Load(), r.workerCalls)
	}
	inputs, err = restarted.StoredInputs(r.ctx, taskOne)
	must(t, err)
	row, err = restarted.Task(r.ctx, taskOne)
	must(t, err)
	wantState, wantCommands, wantDelegated := ports.TaskState("completed"), 0, 2
	switch scenario {
	case "failed":
		wantState, wantCommands, wantDelegated = "blocked", 1, 1
	case "changed":
		wantCommands, wantDelegated = 2, 0
	}
	if len(inputs) != 1 || row.Summary.State != wantState || len(localCommands) != wantCommands {
		t.Fatalf("wrong result after reconciliation: state=%+v inputs=%d host commands=%v", row.Summary, len(inputs), localCommands)
	}
	if scenario == "manual" {
		rows, err := restarted.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		found := false
		for _, n := range rows {
			if n.Kind == ports.NoticeCompletion && strings.Contains(n.Body, string(*last.RunID)) {
				found = true
				requireActionableBody(t, n.Body, "宿主检查通过", "待人工验收")
			}
		}
		if !found {
			t.Fatal("host continuation did not carry a completion receipt")
		}
	}
	if scenario == "failed" && localCommands[0] != commands[0].Argv[2] {
		t.Fatalf("wrong failure scope: %v", localCommands)
	}
	checks, err := restarted.CurrentChecks(r.ctx, taskOne, last.RunID)
	must(t, err)
	delegated := 0
	for _, check := range checks {
		if check.Delegated != nil && check.Delegated.ID == receipt.Event.ID {
			delegated++
		}
	}
	if delegated != wantDelegated {
		t.Fatalf("wrong delegated check provenance: %+v", checks)
	}
	if operatorSurface {
		assertHostOperatorSurface(t, r, *last.RunID, "product_repair", ports.ResponsibleWorker, "", "failed")
		notices, err := restarted.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		found := false
		for _, n := range notices {
			found = found || n.Kind == ports.NoticeFailure && strings.Contains(n.Body, "product_repair") &&
				strings.Contains(n.Body, "Responsible: worker") && strings.Contains(n.Body, "passing results")
		}
		if !found {
			t.Fatalf("missing repair notice: %+v", notices)
		}
	}
	status, err := r.queries.Status(r.ctx, ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}, ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
	must(t, err)
	if status.HostCheckHandoff == nil || status.HostCheckHandoff.Receipt != receipt.Event.ID || (wantState == "completed" && !status.HostCheckHandoff.Covered) {
		wire, _ := json.Marshal(status.HostCheckHandoff)
		t.Fatalf("wrong status proof: %s", wire)
	}
}

func testHostCheckChangedInput(t *testing.T, r *reviewRegression, ref ports.HostCheckHandoffRef, actor ports.HostCheckActor) {
	t.Helper()
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
	target := ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}
	change := target
	change.Key = pointer(ports.RequestKey("updated-scope"))
	_, err := r.app.InputAdd(r.ctx, caller, ports.InputAddRequest{Mutation: change, Text: "updated business scope"})
	must(t, err)
	r.app.Launcher = hostFixtureLauncher{launch: func(_ context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		if prep.Kind != ports.RunResume || prep.Task.ID != taskOne || prep.RunID == runOne || !prep.ForceHostCheckResume {
			t.Errorf("force reopened the wrong worker: %+v", prep)
		}
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	_, err = r.app.ContinueHostCheck(r.ctx, ref, actor, actor, nil)
	requireCode(t, err, ports.ErrInputPending)
	_, err = r.app.Resume(r.ctx, caller, ports.ResumeRequest{Mutation: target})
	requireCode(t, err, ports.ErrHostCheckHandoffPending)
	if !strings.Contains(err.Error(), "updated input revision") {
		t.Fatalf("missing changed-input explanation: %v", err)
	}
	var out, stderr bytes.Buffer
	if code := cli.Run(r.ctx, cli.Options{Gateway: r.gw, Out: &out, Err: &stderr}, []string{"resume", string(taskOne), "--force"}); code != 0 {
		t.Fatalf("force resume failed: %s %s", out.String(), stderr.String())
	}
	view, err := r.store.ReadHostCheckHandoff(r.ctx, ref)
	must(t, err)
	inputs, err := r.store.StoredInputs(r.ctx, taskOne)
	must(t, err)
	if view.State != ports.HostHandoffInactive || view.Input != nil || view.Receipt == nil || len(inputs) != 1 {
		t.Fatalf("force resume discarded evidence or imported an obsolete receipt: %+v, %d inputs", view, len(inputs))
	}
}

func executeHostCheckFixture(t *testing.T, ctx context.Context, wt ports.Worktree, commands []ports.HostCheckCommand, node ports.NodeBinding) []ports.HostCheckCommandResult {
	t.Helper()
	var results []ports.HostCheckCommandResult
	for _, command := range commands {
		run, err := (platform.Executor{}).Run(ctx, ports.ExecRequest{Directory: wt.Path, Argv: command.Argv,
			Env: []string{"PATH=/usr/bin:/bin"}, Role: ports.ProcessCheck, NewSession: true}, ports.ExecHooks{})
		must(t, err)
		if run.ExitCode == nil {
			t.Fatalf("no exit from fixture: %+v", run)
		}
		state := ports.HostCheckPassed
		if *run.ExitCode != 0 {
			state = ports.HostCheckFailed
		}
		check := ports.HostCheckCommandResult{Result: state, ExitCode: run.ExitCode,
			Artifacts: []ports.HostCheckObjectRef{{ID: command.Artifacts[0], Node: node, SHA256: contract.SHA256([]byte(command.Artifacts[0] + "\n"))}}}
		for _, id := range command.Cases {
			check.Cases = append(check.Cases, ports.HostCheckFinding{ID: id, Result: state})
		}
		for _, id := range command.Assertions {
			check.Assertions = append(check.Assertions, ports.HostCheckFinding{ID: id, Result: state})
		}
		results = append(results, check)
	}
	return results
}

type hostFixtureLauncher struct {
	launch   func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error)
	observer *runtime.Launcher
}

func (l hostFixtureLauncher) Launch(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
	return l.launch(ctx, prep)
}

func (l hostFixtureLauncher) ReconcileLaunch(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
	if l.observer == nil {
		return ports.LaunchReceipt{State: ports.EffectUnknown}, nil
	}
	return l.observer.ReconcileLaunch(ctx, prep)
}

func TestActionableNoticeEvidenceHostContinuation(t *testing.T) {
	requireGitIntegration(t)
	testHostCheckReceiptAndResume(t, "manual", false)
}
