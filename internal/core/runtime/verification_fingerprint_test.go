package runtime_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

type fingerprintWorker func(ports.WorkerRequest) ports.WorkerResult

func (f fingerprintWorker) RunWorker(_ context.Context, request ports.WorkerRequest) (ports.WorkerResult, error) {
	return f(request), nil
}

type fingerprintCheck func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)

func (f fingerprintCheck) Start(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
	return nil, fmt.Errorf("unexpected streaming check")
}

func (f fingerprintCheck) Run(ctx context.Context, request ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	return f(ctx, request, hooks)
}

type fingerprintFixture struct {
	store      *sqlite.Local
	executor   *runtime.Executor
	prep       ports.RunPreparation
	codec      contract.Codec
	db         string
	bin        string
	calls      int
	lastPrompt string
}

func fingerprintMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newFingerprintFixture(t *testing.T, attempts int, policy ports.VerificationPolicy, check ports.Exec, configure ...func(map[string]any, map[string]any)) *fingerprintFixture {
	t.Helper()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	fingerprintMust(t, err)
	for _, name := range []string{"HOME", "ATO_HOME", "CODEX_HOME"} {
		path := filepath.Join(root, name)
		fingerprintMust(t, os.Mkdir(path, 0700))
		t.Setenv(name, path)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("ATO_REPO_ROOT", "")
	t.Setenv("ATO_REPO_ALIAS", "")
	t.Setenv("ATO_REPO_KEY", "")
	repository := ports.Repository{Alias: "fixture", Root: filepath.Join(root, "fixture"), Key: ports.RepoKey(filepath.Join(root, "fixture", ".git"))}
	fingerprintMust(t, os.Mkdir(repository.Root, 0700))
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repository.Root
		output, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v failed: %v", args, err)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "--object-format=sha1")
	fingerprintMust(t, os.WriteFile(filepath.Join(repository.Root, "example.txt"), []byte("synthetic baseline\n"), 0600))
	git("add", "--", "example.txt")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "baseline")
	base := git("rev-parse", "HEAD")
	worker := map[string]any{
		"objective": "verification fixture", "scope": "synthetic local repository", "authorization": "temporary files",
		"max_attempts": attempts, "acceptance": []map[string]any{{"id": "behavior", "kind": "command",
			"description": "fixture check", "checks": [][]string{{"fixture-check"}}}},
	}
	if policy != "" {
		worker["verification_policy"] = policy
	}
	specInput := map[string]any{"schema_version": 1, "repo": repository.Alias, "base_ref": base, "worker_contract": worker}
	for _, apply := range configure {
		apply(specInput, worker)
	}
	raw, err := contract.Encode(specInput)
	fingerprintMust(t, err)
	process := platform.Inspector{}
	platformExec := platform.Executor{Inspector: process}
	codec := contract.Codec{Exec: platformExec, ATOHome: os.Getenv("ATO_HOME")}
	spec, err := codec.NormalizeTask(ctx, ports.SpecNormalization{Repository: repository, Source: ports.SpecSource{RepoAlias: repository.Alias, RawSpec: raw}})
	if err != nil {
		t.Fatalf("normalize fixture specification: %v", err)
	}
	if spec.Contract.VerificationPolicy != policy ||
		(policy == "" && strings.Contains(string(spec.Document), "verification_policy")) {
		t.Fatalf("unexpected frozen policy: %s", spec.Document)
	}
	db := filepath.Join(root, "tasks.db")
	fingerprintMust(t, sqlite.InitializeLocal(ctx, db))
	store, err := sqlite.OpenLocal(ctx, db, codec, "fixture", false, process)
	fingerprintMust(t, err)
	t.Cleanup(func() { fingerprintMust(t, store.Close()) })
	gitRepository := &gitops.Repository{WorktreesDir: filepath.Join(root, "worktrees"), ArtifactsDir: filepath.Join(root, "artifacts"),
		CanonicalJSON: codec.CanonicalJSON, FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	taskID, err := contract.NewID("task")
	fingerprintMust(t, err)
	runID, err := contract.NewID("run")
	fingerprintMust(t, err)
	binding := ports.TaskBinding{ID: ports.TaskID(taskID), Kind: ports.StandaloneTask, Repository: repository}
	wt, err := gitRepository.Create(ctx, binding, spec)
	if err != nil {
		t.Fatalf("create fixture worktree: %v", err)
	}
	prep := ports.RunPreparation{Task: binding, RunID: ports.RunID(runID), Kind: ports.RunInitial, Frozen: spec, Worktree: &wt}
	_, err = store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt, Reviewer: spec.Reviewer}, Run: &prep})
	if err != nil {
		t.Fatalf("create fixture task: %v", err)
	}
	f := &fingerprintFixture{store: store, prep: prep, codec: codec, db: db, bin: filepath.Join(root, "bin")}
	fingerprintMust(t, os.Mkdir(f.bin, 0700))
	if check == nil {
		check = platformExec
	}
	f.executor = &runtime.Executor{
		Rows: store, Runs: store, Material: store,
		Verify: store, Proof: store, Worktrees: gitRepository, Products: gitRepository, Publication: store,
		Checks:    verification.Checks{Tasks: store, Tx: store, Products: gitRepository, Env: []string{"PATH=" + f.bin}, Exec: check},
		Packages:  verification.Packages{Git: gitRepository, Exec: platformExec, Env: []string{}},
		Inspector: process, Locks: platform.Locks{}, StateRoot: root, RuntimeRoot: filepath.Join(root, "runtime"),
		Redact: func(s string) string { return s }, Codec: codec,
		Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
			f.calls++
			f.lastPrompt = req.Prompt
			fingerprintMust(t, os.WriteFile(filepath.Join(req.Worktree, "example.txt"), []byte(fmt.Sprintf("fixture turn %d\n", f.calls)), 0600))
			out := ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
			for _, item := range req.RepairItems {
				out.RepairChecks = append(out.RepairChecks, ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "example.txt", Lines: "L1", Observation: "change | fixture " + item.ID})
			}
			return out
		})},
	}
	return f
}

func (f *fingerprintFixture) run(t *testing.T, state ports.TaskState, reason ports.ErrorCode) ports.TaskRecord {
	t.Helper()
	fingerprintMust(t, f.executor.Execute(t.Context(), f.prep))
	row, err := f.store.Task(t.Context(), f.prep.Task.ID)
	fingerprintMust(t, err)
	got := ports.ErrorCode("")
	if row.Summary.Blocker != nil {
		got = *row.Summary.Blocker
	}
	if row.Summary.State != state || got != reason {
		t.Fatalf("state=%s reason=%s, want %s/%s", row.Summary.State, got, state, reason)
	}
	return row
}

func (f *fingerprintFixture) prepare(t *testing.T, kind ports.RunKind) {
	t.Helper()
	row, err := f.store.Task(t.Context(), f.prep.Task.ID)
	fingerprintMust(t, err)
	runID, err := contract.NewID("run")
	fingerprintMust(t, err)
	f.prep.RunID, f.prep.Kind, f.prep.ExpectedRowRevision = ports.RunID(runID), kind, row.Revision
	f.prep.VerificationOnly = kind == ports.RunRecheck
	_, err = f.store.PrepareRun(t.Context(), f.prep)
	fingerprintMust(t, err)
}

func (f *fingerprintFixture) ledger(t *testing.T) *ports.VerificationLedger {
	t.Helper()
	ledger, err := f.store.ReadVerificationLedger(t.Context(), f.prep.Task, true)
	fingerprintMust(t, err)
	if ledger == nil {
		t.Fatal("missing verification ledger")
	}
	return ledger
}

func processResult(code int, output string) ports.ProcessResult {
	state := platform.OK
	if code != 0 {
		state = platform.ProcessError
	}
	return ports.ProcessResult{ExitCode: &code, Cleanup: ports.ProcessExited, Code: state, Stdout: []byte(output)}
}

func TestVerificationFingerprintAcrossResume(t *testing.T) {
	checks := 0
	f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		checks++
		name := "TestOne"
		if checks >= 4 {
			name = "TestTwo"
		}
		if checks == 5 {
			return processResult(0, ""), nil
		}
		return processResult(1, fmt.Sprintf("--- FAIL: %s (%d.123s)\n/tmp/go-build%d/main.go: no such file or directory (pid=%d)\nFAIL example.org/fixture %d.123s\n", name, checks, checks, checks, checks)), nil
	}))
	f.run(t, "blocked", "CHECKS_FAILED")
	if f.calls != 2 || !strings.Contains(f.lastPrompt, "fixture-check") {
		t.Fatalf("calls=%d, missing first rework or reproduction command", f.calls)
	}
	f.prepare(t, ports.RunResume)
	f.run(t, "blocked", "CHECKS_FAILED")
	f.prepare(t, ports.RunResume)
	f.run(t, "completed", "")
	ledger := f.ledger(t)
	if f.calls != 5 || len(ledger.History) != 4 || len(ledger.Issues) != 2 {
		t.Fatalf("calls=%d ledger=%+v", f.calls, ledger)
	}
	a, b, c, d := ledger.History[0], ledger.History[1], ledger.History[2], ledger.History[3]
	if !a.RepairAuthorized || b.RepairAuthorized || c.RepairAuthorized || !d.RepairAuthorized ||
		a.Product == b.Product || b.Run == c.Run || a.Issues[0].Fingerprint != c.Issues[0].Fingerprint ||
		b.Issues[0].Fingerprint != c.Issues[0].Fingerprint || c.Issues[0].Fingerprint == d.Issues[0].Fingerprint ||
		c.Issues[0].AutoReworks != 1 || c.Issues[0].Responsible != "worker" || c.Issues[0].CheckRowID == nil ||
		c.Issues[0].ReceiptID == "" || c.Reason != "fingerprint_rework_consumed" {
		t.Fatalf("unexpected verification dispositions: %+v", ledger.History)
	}
	checkConsumedDiagnosis(t, f.prep.Task.ID, c, *c.Dispatch, "CHECKS_FAILED", "check_loop", "inspect_retained_evidence")
	view := ports.StatusView{Execution: ports.ExecutionView{Verification: ledger}}
	if presentation.New().Status(view)["verification_ledger"] != ledger {
		t.Fatal("shared status projection omits the ledger")
	}
}

func TestVerificationFingerprintContinuousFailureLimitAndHistoricalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		policy    ports.VerificationPolicy
		wantCalls int
	}{
		{"different_fingerprints_share_limit", ports.VerificationFingerprintV1, 2},
		{"historical_frozen_spec", "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks := 0
			f := newFingerprintFixture(t, tc.wantCalls, tc.policy, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				checks++
				name := "TestOne"
				if tc.policy != "" && checks > 1 {
					name = "TestTwo"
				}
				return processResult(1, "--- FAIL: "+name+" (0.01s)\npermission denied\n"), nil
			}))
			f.run(t, "blocked", "CHECKS_FAILED")
			ledger := f.ledger(t)
			if f.calls != tc.wantCalls || len(ledger.History) != tc.wantCalls || ledger.Latest.RepairAuthorized ||
				ledger.Latest.Issues[0].Attribution != ports.VerificationImplementation {
				t.Fatalf("calls=%d ledger=%+v", f.calls, ledger)
			}
			if tc.policy == "" && (len(ledger.Issues) != 1 || ledger.Issues[0].AutoReworks != 2 || ledger.Policy != ports.VerificationObserveV1) ||
				tc.policy != "" && (len(ledger.Issues) != 2 || ledger.Issues[1].AutoReworks != 0) {
				t.Fatalf("limits applied to wrong fingerprints: %+v", ledger.Issues)
			}
		})
	}
}

type replayDisposition struct {
	*sqlite.Local
	other *sqlite.Local
}

func (r replayDisposition) DecideVerification(ctx context.Context, req ports.VerificationDecision) (ports.VerificationDisposition, error) {
	type result struct {
		disposition ports.VerificationDisposition
		err         error
	}
	done := make(chan result, 2)
	for _, store := range []*sqlite.Local{r.Local, r.other} {
		go func() {
			d, err := store.DecideVerification(ctx, req)
			done <- result{d, err}
		}()
	}
	a, b := <-done, <-done
	if a.err != nil || b.err != nil || a.disposition.Event != b.disposition.Event ||
		a.disposition.RepairAuthorized != b.disposition.RepairAuthorized {
		return a.disposition, fmt.Errorf("concurrent replay diverged: %+v / %+v", a, b)
	}
	return a.disposition, nil
}

func TestVerificationFingerprintConcurrentReplay(t *testing.T) {
	f := newFingerprintFixture(t, 4, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		return processResult(1, "--- FAIL: TestConcurrent (0.01s)\n"), nil
	}))
	other, err := sqlite.OpenLocal(t.Context(), f.db, f.codec, "fixture", false, platform.Inspector{})
	fingerprintMust(t, err)
	t.Cleanup(func() { fingerprintMust(t, other.Close()) })
	f.executor.Runs = replayDisposition{f.store, other}
	f.run(t, "blocked", "CHECKS_FAILED")
	ledger := f.ledger(t)
	if f.calls != 2 || len(ledger.History) != 2 || len(ledger.Issues) != 1 || ledger.Issues[0].AutoReworks != 1 {
		t.Fatalf("calls=%d ledger=%+v", f.calls, ledger)
	}
}

func TestVerificationFingerprintEnvironmentRecheck(t *testing.T) {
	f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, nil)
	first := f.run(t, "blocked", ports.ErrVerificationEnvironment)
	if first.Product == nil {
		t.Fatal("environment failure lost its candidate")
	}
	f.prepare(t, ports.RunRecheck)
	second := f.run(t, "blocked", ports.ErrVerificationEnvironment)
	if second.Product == nil || first.Product.ID != second.Product.ID {
		t.Fatal("environment recheck changed the candidate")
	}
	path := filepath.Join(f.prep.Worktree.Path, "example.txt")
	original, err := os.ReadFile(path)
	fingerprintMust(t, err)
	fingerprintMust(t, os.WriteFile(path, []byte("different candidate"), 0600))
	f.prepare(t, ports.RunRecheck)
	f.run(t, "blocked", ports.ErrProductChanged)
	fingerprintMust(t, os.WriteFile(path, original, 0600))
	fingerprintMust(t, os.WriteFile(filepath.Join(f.bin, "fixture-check"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	f.prepare(t, ports.RunRecheck)
	final := f.run(t, "completed", "")
	ledger := f.ledger(t)
	if f.calls != 1 || final.Product == nil || final.Product.ID != first.Product.ID || len(ledger.Issues) != 1 || len(ledger.Rechecks) != 2 ||
		ledger.Issues[0].AutoReworks != 0 || ledger.Issues[0].EnvironmentRechecks != 2 ||
		ledger.Issues[0].Responsible != "execution_host" || ledger.Issues[0].Code != ports.ErrCheckToolMissing ||
		ledger.Rechecks[1].FailureEvent != ledger.History[1].Event {
		t.Fatalf("calls=%d candidate=%+v ledger=%+v", f.calls, final.Product, ledger)
	}
}

func TestVerificationFingerprintDiagnosticPreservesFailedGate(t *testing.T) {
	calls := 0
	f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		calls++
		if calls == 1 {
			return processResult(-9, "interrupted"), nil
		}
		return processResult(0, ""), nil
	}))
	f.run(t, "blocked", "CHECKS_FAILED")
	ledger := f.ledger(t)
	issue := ledger.Issues[0]
	if f.calls != 1 || calls != 2 || issue.Attribution != ports.VerificationUnknown || issue.AutoReworks != 0 ||
		issue.Probe == nil || issue.Probe.Result != "passed" || ledger.Latest.Reason != "diagnosis_required" {
		t.Fatalf("worker calls=%d check calls=%d ledger=%+v", f.calls, calls, ledger)
	}
}

type fingerprintReview func() ports.ReviewResult

func (f fingerprintReview) RunReview(context.Context, ports.ReviewRequest) (ports.ReviewResult, error) {
	return f(), nil
}

func TestVerificationFingerprintResetsContinuousCountAfterPass(t *testing.T) {
	checks, reviews := 0, 0
	f := newFingerprintFixture(t, 2, ports.VerificationFingerprintV1, fingerprintCheck(func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		checks++
		switch checks {
		case 1, 5:
			return processResult(1, "--- FAIL: TestFirst (0.01s)"), nil
		case 3:
			return processResult(1, "--- FAIL: TestSecond (0.01s)"), nil
		default:
			return processResult(0, ""), nil
		}
	}), func(spec, _ map[string]any) {
		spec["reviewer"] = map[string]any{"agent": map[string]any{"kind": "codex"}}
	})
	f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: fingerprintReview(func() ports.ReviewResult {
		reviews++
		check := "criterion behavior\nrule behavior\noriginal case fail | empty | example.txt#change | failed\nvariant case pass | absent | example.txt | passed"
		evidence := fmt.Sprintf("fixture %d", reviews)
		if reviews > 1 {
			check = "recheck F1 unresolved\nrule 1 fail | empty | example.txt#change | failed\noriginal empty | failed\nvariant absent | passed"
			evidence = "remaining 1\n" + evidence
		}
		return ports.ReviewResult{OK: true, Code: "OK", Verdict: &ports.ReviewVerdict{
			Verdict: "request_changes", Summary: "fixture review", CheckedItems: []string{check},
			Findings: []ports.Finding{{ID: "F1", Severity: "blocker", Category: "correctness", File: "example.txt",
				Lines: "L1", Title: "Review request", Evidence: evidence, RequiredFix: "item empty | example.txt#change | change fixture\noriginal empty\nvariant absent"}},
			Assessments: &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: "pass", Summary: "fixture"},
				CodeQuality: ports.Assessment{Conclusion: "pass", Summary: "fixture"}},
		}}
	})}
	f.run(t, "blocked", "CHECKS_FAILED")
	ledger := f.ledger(t)
	if f.calls != 5 || reviews != 2 || len(ledger.History) != 3 || !ledger.History[0].RepairAuthorized ||
		!ledger.History[1].RepairAuthorized || ledger.Latest.Reason != "fingerprint_rework_consumed" {
		t.Fatalf("worker=%d reviews=%d ledger=%+v", f.calls, reviews, ledger)
	}
}

func TestVerificationFingerprintGuardrailUsesRetainedEvidence(t *testing.T) {
	check := fingerprintCheck(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		t.Fatal("guardrail violation reached the independent command")
		return ports.ProcessResult{}, nil
	})
	f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, check, func(spec, _ map[string]any) {
		spec["guardrails"] = map[string]any{"protected_paths": []string{"example.txt"}}
	})
	f.run(t, "blocked", ports.ErrGuardrailViolation)
	ledger := f.ledger(t)
	if f.calls != 2 || len(ledger.History) != 2 || len(ledger.Issues) != 1 || ledger.Issues[0].AutoReworks != 1 ||
		ledger.Latest.Guardrail == nil || ledger.Latest.Dispatch != nil || ledger.Latest.Reason != "fingerprint_rework_consumed" {
		t.Fatalf("worker=%d ledger=%+v", f.calls, ledger)
	}
	checkConsumedDiagnosis(t, f.prep.Task.ID, *ledger.Latest, *ledger.Latest.Guardrail, ports.ErrGuardrailViolation, "guardrail_loop", "revisit_design_or_scope")
}

func checkConsumedDiagnosis(t *testing.T, id ports.TaskID, v ports.VerificationDisposition, failure ports.EventID, reason ports.ErrorCode, category, action string) {
	t.Helper()
	facts := task.StallFacts{
		StallEvidence: task.StallEvidence{
			Binding: task.StallBinding{Task: id, Run: v.Run, Attempt: v.Attempt, Product: v.Product, InputRevision: &v.InputRevision, Revision: new(ports.Revision(1))},
			State:   "blocked", Reason: reason, Stage: "verify", Verification: &v,
		},
		Policy: v.Policy, FailureEvent: failure,
	}
	d := task.DiagnoseStall(facts)
	if d.Category != category || d.RecommendedAction != action || d.Verification == nil || d.Verification.Event != v.Event {
		t.Fatalf("diagnosis %s/%s, gaps %v", d.Category, d.RecommendedAction, d.Missing)
	}
}

func TestVerificationFingerprintEnvironmentRecoverableBeforePublication(t *testing.T) {
	f := newFingerprintFixture(t, 3, ports.VerificationFingerprintV1, nil, func(_, worker map[string]any) {
		worker["commit_on_completion"] = true
	})
	first := f.run(t, "blocked", ports.ErrVerificationEnvironment)
	fingerprintMust(t, os.WriteFile(filepath.Join(f.bin, "fixture-check"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	f.prepare(t, ports.RunRecheck)
	final := f.run(t, "completed", "")
	if f.calls != 1 || first.Product == nil || final.Product == nil || final.Product.ID != first.Product.ID ||
		final.HostGit == nil || final.HostGit.State != ports.EffectApplied {
		t.Fatalf("worker=%d publication=%+v", f.calls, final.HostGit)
	}
}

func TestWorkerBlockedHostVerification(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		edit, suggest, recover bool
	}{
		{"verify", true, true, false},
		{"empty", false, true, false},
		{"recheck", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFingerprintFixture(t, 1, "", nil, func(_, worker map[string]any) {
				worker["commit_on_completion"] = true
			})
			// Exercise the same inherited PATH and credential filtering as the
			// host executor, including command lookup by the check's child shell.
			t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "synthetic-host-credential")
			t.Setenv("ATO_SOURCES_FILE", filepath.Join(f.bin, "private-sources.json"))
			t.Setenv("COPIED_SOURCES", "prefix "+os.Getenv("ATO_SOURCES_FILE"))
			checks := f.executor.Checks.(verification.Checks)
			checks.Env = nil
			f.executor.Checks = checks
			fingerprintMust(t, os.WriteFile(filepath.Join(f.bin, "fixture-check"), []byte("#!/bin/sh\ntest -z \"$ATO_SERVER_TOKEN_FIXTURE$ATO_SOURCES_FILE$COPIED_SOURCES\" && fixture-child\n"), 0700))
			fingerprintMust(t, os.WriteFile(filepath.Join(f.bin, "fixture-child"), []byte("#!/bin/sh\nexit 0\n"), 0700))
			f.executor.Workers[ports.ProviderCodex] = fingerprintWorker(func(req ports.WorkerRequest) ports.WorkerResult {
				f.calls++
				w := ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, ExitCode: new(0)}
				if tc.edit {
					fingerprintMust(t, os.WriteFile(filepath.Join(req.Worktree, "added.txt"), []byte("edit"), 0600))
				}
				if tc.suggest {
					w.AcceptanceSuggestions = []string{"behavior"}
				}
				return w
			})
			if tc.recover {
				_, err := f.store.AppendInput(t.Context(), f.prep.Task, "fixture", ports.OriginCLI, ports.InputAddRequest{Text: "Prior worker input", Mutation: ports.Mutation{Key: new(ports.RequestKey("prior-input"))}})
				fingerprintMust(t, err)
			}
			if !tc.suggest || !tc.edit {
				row := f.run(t, "blocked", "WORKER_BLOCKED")
				if row.HostGit != nil {
					t.Fatal("blocked worker published before verification")
				}
				if !tc.recover {
					return
				}
				app := application.Local{Rows: f.store, Worktrees: f.executor.Worktrees}
				prep, err := app.PrepareRecheck(t.Context(), row, false)
				fingerprintMust(t, err)
				f.prep = prep
				f.prepare(t, ports.RunRecheck)
			}
			final := f.run(t, "completed", "")
			if f.calls != 1 || final.HostGit == nil || final.HostGit.State != ports.EffectApplied {
				t.Fatalf("worker calls %d, publication %+v", f.calls, final.HostGit)
			}
		})
	}
}
