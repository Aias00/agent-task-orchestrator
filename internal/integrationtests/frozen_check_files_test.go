package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

const checkScript = "scripts/check.sh"
const trustedCheck = "set -e\n. scripts/helper.sh\ntest \"$fixture_value\" = expected\nprintf 'checked\\n' >> \"$1\"\n"
const changedCheck = "printf 'tampered check ran\\n' >> \"$1\"\nexit 0\n"

func seedCheckFiles(t *testing.T, root string) {
	t.Helper()
	must(t, os.Mkdir(filepath.Join(root, "scripts"), 0700))
	must(t, os.WriteFile(filepath.Join(root, checkScript), []byte(trustedCheck), 0600))
	must(t, os.WriteFile(filepath.Join(root, "scripts/helper.sh"), []byte("fixture_value=expected\n"), 0600))
	must(t, os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"scripts":{"test":"false"}}`), 0600))
}

func requireCheckFilesIntegration(t *testing.T) {
	t.Helper()
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires opt-in to isolated Git integration")
	}
}

func newFrozenCheckFixture(t *testing.T, protect, npm bool, attempts int, before ...[]string) (*reviewRegression, string) {
	t.Helper()
	return newFrozenCheckFixtureWithScript(t, protect, npm, attempts, trustedCheck, before...)
}

func newFrozenCheckFixtureWithScript(t *testing.T, protect, npm bool, attempts int, script string, before ...[]string) (*reviewRegression, string) {
	t.Helper()
	f := newLocal(t)
	must(t, os.Mkdir(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
	seedCheckFiles(t, f.repo.Root)
	if script != trustedCheck {
		must(t, os.WriteFile(filepath.Join(f.repo.Root, checkScript), []byte(script), 0600))
	}
	git(f.repo.Root, "add", ".")
	git(f.repo.Root, "commit", "-m", "test baseline")
	base := string(git(f.repo.Root, "rev-parse", "HEAD"))
	sentinel := filepath.Join(f.root, "check-executed")
	argv := append(before, []string{"/bin/sh", checkScript, sentinel})
	if npm {
		argv = append(argv, []string{"npm", "test"})
	}
	raw := map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base, "worker_contract": map[string]any{
		"objective": "verify fixture product", "scope": "temporary checkout", "authorization": "fixture files",
		"max_attempts": attempts, "acceptance": []map[string]any{
			{"id": "fixture", "kind": "command", "description": "fixture check", "checks": argv},
		},
	}}
	if protect {
		raw["check_files"] = []string{"scripts/helper.sh"}
		// Admission reads the pinned commit even when the submitting checkout
		// already contains different bytes.
		must(t, os.WriteFile(filepath.Join(f.repo.Root, checkScript), []byte(changedCheck), 0600))
	}
	doc, err := contract.Encode(raw)
	must(t, err)
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	spec, err := codec.NormalizeTask(f.ctx, ports.SpecNormalization{
		Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: doc},
	})
	must(t, err)
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	repository := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		},
	}
	wt, err := repository.Create(f.ctx, binding, spec)
	must(t, err)
	r := &reviewRegression{localFixture: f, prep: ports.RunPreparation{
		Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: spec, Worktree: &wt,
	}}
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt,
	}, Run: &r.prep})
	must(t, err)
	r.engine = runtime.Executor{Rows: f.store, Runs: f.store, Material: f.store, Control: f.store,
		Verify: f.store, Proof: f.store, Inspector: f.process, Worktrees: repository, Products: repository,
		Codec: codec, Locks: platform.Locks{}, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
		Checks: verification.Checks{Tasks: f.store, Tx: f.store, Products: repository, Exec: fixtureExec(runFrozenCheckCommand),
			Env: []string{"PATH=/usr/bin:/bin", "HOME=" + f.root}},
		Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
			r.workerCalls++
			return r.onWorker(req)
		})},
	}
	f.app.Products, f.app.Worktrees, f.app.Locks = repository, repository, r.engine.Locks
	f.queries.Git = repository
	return r, sentinel
}

func runFrozenCheckCommand(ctx context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
	cmd.Dir, cmd.Env = req.Directory, req.Env
	out, err := cmd.CombinedOutput()
	result := ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited, Stdout: out}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		result.Code, result.ExitCode = platform.ProcessError, pointer(exit.ExitCode())
		return result, nil
	}
	return result, err
}

func TestFrozenCheckFilesTamper(t *testing.T) {
	requireCheckFilesIntegration(t)
	for _, scenario := range []struct {
		name, path string
		change     func(string) error
	}{
		{"script", checkScript, func(p string) error { return os.WriteFile(p, []byte(changedCheck), 0600) }},
		{"package", "package.json", func(p string) error { return os.WriteFile(p, []byte(`{"scripts":{"test":"true"}}`), 0600) }},
		{"symlink", checkScript, func(p string) error {
			if err := os.Remove(p); err != nil {
				return err
			}
			return os.Symlink("/dev/null", p)
		}},
		{"symlink_parent", "scripts", func(p string) error {
			if err := os.Rename(p, p+"-original"); err != nil {
				return err
			}
			return os.Symlink("scripts-original", p)
		}},
		{"missing", checkScript, os.Remove},
		{"mode", checkScript, func(p string) error { return os.Chmod(p, 0700) }},
		{"indirect", "scripts/helper.sh", func(p string) error { return os.WriteFile(p, nil, 0600) }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			r, sentinel := newFrozenCheckFixture(t, true, scenario.name == "package", 1)
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				must(t, scenario.change(filepath.Join(req.Worktree, scenario.path)))
				return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
			}
			row := r.run(t, "blocked", ports.ErrGuardrailViolation)
			checks, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
			must(t, err)
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) || len(checks) != 0 || row.Product != nil {
				t.Fatalf("tampered candidate reached acceptance: sentinel %v, receipts %d", err, len(checks))
			}
		})
	}
	t.Run("ignored_after_index_removal", func(t *testing.T) {
		r, sentinel := newFrozenCheckFixture(t, true, false, 1)
		git := fixtureGit(t, r.localFixture)
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			git(req.Worktree, "rm", "--cached", "--", checkScript)
			must(t, os.WriteFile(filepath.Join(req.Worktree, ".gitignore"), []byte("/"+checkScript+"\n"), 0600))
			git(req.Worktree, "check-ignore", "--", checkScript)
			read, err := os.ReadFile(filepath.Join(req.Worktree, checkScript))
			must(t, err)
			if string(read) != trustedCheck {
				t.Fatal("fixture must preserve the checked bytes on disk")
			}
			return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
		}
		row := r.run(t, "blocked", ports.ErrGuardrailViolation)
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) || row.Product != nil {
			t.Fatalf("check ran on a file omitted from the candidate: %v", err)
		}
		repo := r.engine.Products.(*gitops.Repository)
		wt := runtime.Worktree(*row.Worktree)
		snapshot, err := repo.Snapshot(r.ctx, wt)
		must(t, err)
		_, err = repo.RetainProduct(r.ctx, wt, snapshot.ID, false)
		requireCode(t, err, ports.ErrGuardrailViolation)
	})
	t.Run("between_commands", func(t *testing.T) {
		r, sentinel := newFrozenCheckFixture(t, true, false, 1, []string{"/bin/sh", "-ec",
			"if test -f trigger; then printf 'fixture_value=changed\\n' > scripts/helper.sh; fi"})
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			must(t, os.WriteFile(filepath.Join(req.Worktree, "trigger"), nil, 0600))
			return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
		}
		row := r.run(t, "blocked", ports.ErrGuardrailViolation)
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) || row.Product != nil {
			t.Fatalf("check after file drift executed: %v", err)
		}
		must(t, os.Remove(filepath.Join(row.Worktree.Path, "trigger")))
		must(t, os.WriteFile(filepath.Join(row.Worktree.Path, "scripts/helper.sh"), []byte("fixture_value=expected\n"), 0600))
		r.prepareRecheck(t)
		r.run(t, "completed", "")
		got, err := os.ReadFile(sentinel)
		must(t, err)
		if string(got) != "checked\n" || r.workerCalls != 1 {
			t.Fatalf("recheck failed to recover from a stopped batch: %q", got)
		}
	})
}

type frozenCheckRunner func(context.Context, ports.CheckRequest) (ports.CheckSet, error)

func (f frozenCheckRunner) RunChecks(ctx context.Context, req ports.CheckRequest) (ports.CheckSet, error) {
	return f(ctx, req)
}

func TestFrozenCheckFilesReceipt(t *testing.T) {
	requireCheckFilesIntegration(t)
	r, sentinel := newFrozenCheckFixture(t, true, false, 2)
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		data := changedCheck
		if r.workerCalls == 2 {
			data = trustedCheck
		}
		must(t, os.WriteFile(filepath.Join(req.Worktree, checkScript), []byte(data), 0600))
		must(t, os.WriteFile(filepath.Join(req.Worktree, "implemented.txt"), []byte("product\n"), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	checks := r.engine.Checks
	var firstID string
	r.engine.Checks = frozenCheckRunner(func(ctx context.Context, req ports.CheckRequest) (ports.CheckSet, error) {
		delegated := req
		delegated.Handoff = 1
		if _, err := checks.RunChecks(ctx, delegated); err == nil || contract.PublicError(err).Code != ports.ErrUnsupportedCapability {
			t.Fatalf("delegated receipt accepted: %v", err)
		}
		wrongCandidate := req
		product, err := contract.ProductID(contract.SHA256([]byte("different candidate")))
		must(t, err)
		wrongCandidate.Snapshot = &product
		if _, err := checks.RunChecks(ctx, wrongCandidate); err == nil || contract.PublicError(err).Code != ports.ErrProductChanged {
			t.Fatalf("mismatched check candidate accepted: %v", err)
		}
		set, err := checks.RunChecks(ctx, req)
		must(t, err)
		if !set.Passed || len(set.Receipts) != 1 || !contract.ValidSHA(set.CheckFilesSHA256) {
			t.Fatalf("unexpected protected receipts: %+v", set)
		}
		expectRejected := func(wrong ports.CheckSet) {
			t.Helper()
			if err := r.store.SaveChecks(ctx, wrong); err == nil || contract.PublicError(err).Code != ports.ErrInvalidEvidence {
				t.Fatalf("invalid receipt was not rejected: %v", err)
			}
		}
		unbound := set
		unbound.CheckFilesSHA256 = ""
		expectRejected(unbound)
		wrongManifest := set
		wrongManifest.CheckFilesSHA256 = contract.SHA256([]byte("different manifest"))
		expectRejected(wrongManifest)
		replayed := set
		replayed.Receipts = slices.Clone(set.Receipts)
		if firstID == "" {
			firstID = set.Receipts[0].Proof.ReceiptID
			bare, err := contract.CheckReceiptDigest(taskOne, "fixture", "passed", set.Receipts[0].Invocations)
			must(t, err)
			replayed.Receipts[0].Proof.ReceiptID = string(bare)
		} else {
			replayed.Receipts[0].Proof.ReceiptID = firstID
		}
		expectRejected(replayed)
		return set, nil
	})
	initial := r.run(t, "completed", "")
	if r.workerCalls != 2 || initial.Product == nil {
		t.Fatalf("repair did not restore the frozen script: attempts=%d", r.workerCalls)
	}
	r.prepareRecheck(t)
	rechecked := r.run(t, "completed", "")
	receipts, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
	must(t, err)
	read, err := os.ReadFile(sentinel)
	must(t, err)
	if len(receipts) != 1 || receipts[0].Proof.ReceiptID == firstID ||
		receipts[0].CheckFilesSHA256 != initial.Spec.CheckFilesDigest() ||
		string(read) != "checked\nchecked\n" || r.workerCalls != 2 ||
		rechecked.Product == nil || initial.Product.ID != rechecked.Product.ID {
		t.Fatalf("recheck used stale evidence or changed the product: %v, %q", receipts, read)
	}
	status := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
	requireReply(t, status, "")
	view := decode[struct {
		CheckFiles struct {
			Digest ports.SHA256 `json:"manifest_sha256"`
		} `json:"check_files"`
	}](t, status.Data)
	if view.CheckFiles.Digest != initial.Spec.CheckFilesDigest() {
		t.Fatalf("status lost the check manifest: %s", status.Data)
	}
	t.Run("persisted_receipt_mismatch", func(t *testing.T) {
		caller := auth.LocalCaller()
		board := sqlite.ExecutionBoard{Tasks: r.store, AuthorizeBinding: func(context.Context, ports.Caller, ports.TaskBinding, ports.Operation) (bool, error) {
			return true, nil
		}}
		assertApplicability := func(t *testing.T, want string) {
			t.Helper()
			checks, status, err := r.store.VerificationSnapshot(r.ctx, rechecked.Summary.Task, false)
			must(t, err)
			_, goals, err := r.store.GoalVerificationSnapshot(r.ctx, rechecked, "")
			must(t, err)
			compare, err := r.store.RunCompare(r.ctx, taskOne, ports.RunComparePair{LeftRunID: initial.Product.Run.RunID, RightRunID: r.prep.RunID})
			must(t, err)
			if len(checks) != 1 || (checks[0].CheckFilesSHA256 != "") != (want == "passed") ||
				len(status) != 1 || status[0].State != want || len(goals) != 1 || goals[0].State != want ||
				len(compare.Right.Criteria) != 1 || compare.Right.Criteria[0].State != want {
				t.Fatalf("status, goal coverage and run comparison must agree: %v %v %v", status, goals, compare.Right.Criteria)
			}
			deliveryReply := r.gw.Call(r.ctx, caller, ports.OpEvidence, map[string]any{
				"task_id": string(taskOne), "section": string(ports.EvidenceDelivery), "run_id": string(r.prep.RunID),
			})
			requireReply(t, deliveryReply, "")
			delivery := decode[ports.StandaloneDelivery](t, deliveryReply.Data)
			boardFacts, err := board.ReadExecutionBoard(r.ctx, caller, ports.ExecutionBoardQuery{})
			must(t, err)
			group := slices.IndexFunc(boardFacts.Groups, func(g ports.ExecutionBoardGroupSnapshot) bool { return g.Root.TaskID == taskOne })
			if group < 0 || delivery.Run == nil {
				t.Fatal("missing check projections for the fixture task")
			}
			facts := boardFacts.Groups[group].Root
			if want == "passed" {
				if compare.Right.ChecksPassed == nil || !*compare.Right.ChecksPassed || len(compare.Right.Checks) != 1 ||
					compare.Right.Checks[0].State != "passed" || compare.Right.Checks[0].Receipt.ReceiptID != receipts[0].Proof.ReceiptID ||
					delivery.Run.Passed == nil || !*delivery.Run.Passed || len(delivery.Run.Checks) != 1 ||
					delivery.Run.Checks[0].State != "passed" || delivery.Run.Checks[0].Receipt != receipts[0].Proof.ReceiptID ||
					facts.Technical.Checks == nil || facts.ChecksPassedAt == nil {
					t.Fatalf("valid check evidence missing from run compare, delivery or board: %+v %+v %+v", compare.Right, delivery.Run, facts.Technical)
				}
			} else {
				if compare.Right.ChecksPassed != nil || compare.Right.ChecksEventID != nil || len(compare.Right.Checks) != 0 ||
					delivery.Run.Passed != nil || delivery.Run.ChecksEvent != nil || len(delivery.Run.Checks) != 0 ||
					facts.Technical.Checks != nil || facts.ChecksPassedAt != nil {
					t.Fatalf("invalid evidence was exposed by run compare, delivery or board: %+v %+v %+v", compare.Right, delivery.Run, facts.Technical)
				}
				_, err := r.store.RecordAcceptance(r.ctx, rechecked, ports.AcceptRequest{})
				requireCode(t, err, ports.ErrInvalidEvidence)
				requireCode(t, r.store.RequireLandingChecks(r.ctx, rechecked), ports.ErrInvalidEvidence)
			}
			execution, executionErr := r.store.ReadCheckExecution(r.ctx, taskOne, &r.prep.RunID, "")
			progress, progressErr := r.store.ReadCheckProgress(r.ctx, taskOne, r.prep.RunID)
			evidence := r.gw.Call(r.ctx, caller, ports.OpEvidence, map[string]any{"task_id": string(taskOne), "section": "checks"})
			publicStatus := r.gw.Call(r.ctx, caller, ports.OpStatus, map[string]any{"task_id": string(taskOne)})
			requireReply(t, publicStatus, "")
			public := decode[struct {
				Progress *ports.CheckProgress `json:"host_check_progress"`
				Checks   []struct {
					State   string `json:"state"`
					Receipt string `json:"receipt_id"`
				} `json:"checks"`
			}](t, publicStatus.Data)
			if len(public.Checks) != 1 || public.Checks[0].State != want ||
				(public.Checks[0].Receipt == receipts[0].Proof.ReceiptID) != (want == "passed") {
				t.Fatalf("status exposed unexpected check summaries: %+v", public.Checks)
			}
			if want != "passed" {
				requireCode(t, executionErr, ports.ErrInvalidEvidence)
				requireCode(t, progressErr, ports.ErrInvalidEvidence)
				requireReply(t, evidence, ports.ErrInvalidEvidence)
				if execution.Result != nil || progress.LastSettled != nil || public.Progress != nil {
					t.Fatal("invalid evidence was exposed as a settled check result")
				}
				return
			}
			must(t, executionErr)
			must(t, progressErr)
			requireReply(t, evidence, "")
			publicExecution := decode[ports.CheckExecution](t, evidence.Data)
			assertPassed := func(check *ports.CheckExecution) {
				t.Helper()
				if check == nil || check.State != "finished" || check.Result == nil || !check.Result.Passed ||
					!slices.Equal(check.Result.ReceiptIDs, []string{receipts[0].Proof.ReceiptID}) {
					t.Fatalf("missing current check execution receipt: %+v", check)
				}
			}
			assertPassed(&execution)
			assertPassed(progress.LastSettled)
			assertPassed(&publicExecution)
			if public.Progress == nil {
				t.Fatal("status omitted the check progress")
			}
			assertPassed(public.Progress.LastSettled)
		}
		assertApplicability(t, "passed")
		for _, mutation := range []struct {
			field, value, restore string
		}{
			{"receipt_id", firstID, receipts[0].Proof.ReceiptID},
			{"diagnostic_json", `{"invocations":[{"argv":["/bin/true"],"passed":true,"returncode":0}]}`, string(receipts[0].RawDiagnostic)},
			{"diagnostic_json", `{"delegated_receipt":{}}`, string(receipts[0].RawDiagnostic)},
		} {
			fixtureSQL(t, r.localFixture, "UPDATE checks SET "+mutation.field+"=? WHERE task_id=? AND run_id=?", mutation.value, taskOne, r.prep.RunID)
			assertApplicability(t, "pending")
			fixtureSQL(t, r.localFixture, "UPDATE checks SET "+mutation.field+"=? WHERE task_id=? AND run_id=?", mutation.restore, taskOne, r.prep.RunID)
			assertApplicability(t, "passed")
		}
		fixtureSQL(t, r.localFixture, `UPDATE events SET detail_json=json_set(detail_json,'$.check_binding.check_files_sha256',?)
			WHERE task_id=? AND run_id=? AND kind='checks_finished'`, contract.SHA256([]byte("stale manifest")), taskOne, r.prep.RunID)
		assertApplicability(t, "pending")
		fixtureSQL(t, r.localFixture, `UPDATE events SET detail_json=json_set(detail_json,'$.check_binding.check_files_sha256',?)
			WHERE task_id=? AND run_id=? AND kind='checks_finished'`, rechecked.Spec.CheckFilesDigest(), taskOne, r.prep.RunID)
		assertApplicability(t, "passed")
		updateExecutorPID := func(pid int) {
			fixtureSQL(t, r.localFixture, `UPDATE events SET detail_json=json_set(detail_json,'$.executor.pid',?)
				WHERE task_id=? AND run_id=? AND kind=?`, pid, taskOne, r.prep.RunID, ports.CheckExecutionStartedEvent)
		}
		updateExecutorPID(0)
		assertApplicability(t, "pending")
		updateExecutorPID(os.Getpid())
		assertApplicability(t, "passed")

		for _, mutation := range []struct {
			name, field, value, restore string
		}{
			{"extra_receipt", "$.check_row_ids",
				"json_insert(json_extract(detail_json,'$.check_row_ids'),'$[#]',(SELECT id FROM checks WHERE task_id=events.task_id AND run_id<>events.run_id ORDER BY id LIMIT 1))",
				"json_remove(json_extract(detail_json,'$.check_row_ids'),'$[#-1]')"},
			{"wrong_failed_criteria", "$.failed_criteria", "json_array('fixture')", "json_array()"},
			{"contradictory_passed", "$.passed", "json('false')", "json('true')"},
		} {
			t.Run(mutation.name, func(t *testing.T) {
				update := func(value string) {
					fixtureSQL(t, r.localFixture, "UPDATE events SET detail_json=json_set(detail_json,?,"+value+") "+
						"WHERE task_id=? AND run_id=? AND kind='checks_finished'", mutation.field, taskOne, r.prep.RunID)
				}
				update(mutation.value)
				assertApplicability(t, "pending")
				update(mutation.restore)
				assertApplicability(t, "passed")
			})
		}

	})
	t.Run("hard_link_before_manual_acceptance", func(t *testing.T) {
		assertGoalCoverage := func(state, evidenceState string) {
			t.Helper()
			goal, err := r.queries.TaskGoal(r.ctx, auth.LocalCaller(), taskOne)
			must(t, err)
			if len(goal.Criteria) != 1 || goal.Criteria[0].State != state ||
				len(goal.Criteria[0].Evidence) != 1 || goal.Criteria[0].Evidence[0].State != evidenceState {
				t.Fatalf("expected goal %s with %s evidence, got %+v", state, evidenceState, goal.Criteria)
			}
		}
		assertGoalCoverage("covered", "passed")
		wt := runtime.Worktree(*rechecked.Worktree)
		link := filepath.Join(r.root, "check-hard-link")
		must(t, os.Link(filepath.Join(wt.Path, checkScript), link))
		p, err := r.engine.Products.Snapshot(r.ctx, wt)
		must(t, err)
		if p.ID != rechecked.Product.ID {
			t.Fatal("hard link unexpectedly changed the product fingerprint")
		}
		assertGoalCoverage("uncovered", "stale")
		req := ports.AcceptRequest{}
		_, err = r.app.AcceptStandalone(r.ctx, rechecked, req)
		requireCode(t, err, ports.ErrGuardrailViolation)
		must(t, os.Remove(link))
		assertGoalCoverage("covered", "passed")
		_, err = r.app.AcceptStandalone(r.ctx, rechecked, req)
		must(t, err)
	})
	t.Run("manifest_removed_before_recheck", func(t *testing.T) {
		r.prepareRecheck(t)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET spec_json=json_remove(spec_json,'$.frozen_check_files') WHERE id=?", taskOne)
		requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrStateCorrupt)
		got, err := os.ReadFile(sentinel)
		must(t, err)
		if string(got) != "checked\nchecked\n" {
			t.Fatalf("checks ran after losing the frozen manifest: %q", got)
		}
	})
	for _, mutation := range []string{"rewrite", "delete"} {
		t.Run("landing_rejects_main_"+mutation, func(t *testing.T) {
			r, bare := readyProtectedLanding(t)
			git := fixtureGit(t, r.localFixture)
			remote := string(git(bare, "rev-parse", "main"))
			if mutation == "delete" {
				git(r.repo.Root, "rm", "--", checkScript)
			} else {
				must(t, os.WriteFile(filepath.Join(r.repo.Root, checkScript), []byte(changedCheck), 0600))
				git(r.repo.Root, "add", "--", checkScript)
			}
			git(r.repo.Root, "commit", "-m", "change primary check script")
			local := string(git(r.repo.Root, "rev-parse", "main"))
			_, err := r.app.Land(r.ctx, auth.LocalCaller(), ports.LandRequest{TaskID: taskOne, Push: true})
			requireCode(t, err, ports.ErrGuardrailViolation)
			if string(git(r.repo.Root, "rev-parse", "main")) != local || string(git(bare, "rev-parse", "main")) != remote {
				t.Fatal("landing advanced main or the remote despite the invalid merged tree")
			}
		})
	}
	t.Run("last_check_changes_candidate", func(t *testing.T) {
		r, sentinel := newFrozenCheckFixtureWithScript(t, true, false, 1, trustedCheck+
			"printf 'changed by check\n' > implemented.txt\n")
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			must(t, os.WriteFile(filepath.Join(req.Worktree, "implemented.txt"), []byte("product\n"), 0600))
			return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
		}
		row := r.run(t, "blocked", ports.ErrProductChanged)
		read, err := os.ReadFile(sentinel)
		must(t, err)
		checks, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
		must(t, err)
		if row.Product != nil || string(read) != "checked\n" || len(checks) != 1 ||
			checks[0].Proof.Binding.ProductID != nil || checks[0].CheckFilesSHA256 != "" {
			t.Fatalf("drifted product gained reusable evidence: %+v", checks)
		}
		progress, err := r.store.ReadCheckProgress(r.ctx, taskOne, r.prep.RunID)
		must(t, err)
		evidence := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpEvidence, map[string]any{"task_id": string(taskOne), "section": "checks"})
		requireReply(t, evidence, "")
		public := decode[ports.CheckExecution](t, evidence.Data)
		for _, execution := range []*ports.CheckExecution{progress.LastSettled, &public} {
			if execution == nil || execution.State != "finished" || execution.Result == nil || execution.Result.Passed ||
				execution.Result.Failure == nil || *execution.Result.Failure != ports.ErrProductChanged ||
				!slices.Equal(execution.Result.ReceiptIDs, []string{checks[0].Proof.ReceiptID}) {
				t.Fatalf("check execution lost the original drift failure: %+v", execution)
			}
		}
	})

	t.Run("landing_and_push_after_cleanup", testFrozenCheckFilesLanding)
}

func readyProtectedLanding(t *testing.T) (*reviewRegression, string) {
	t.Helper()
	r, _ := newFrozenCheckFixture(t, true, false, 1)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "restore", "--", checkScript)
	git(r.repo.Root, "branch", "-M", "main")
	bare := filepath.Join(r.root, "origin.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
	git(r.repo.Root, "remote", "add", "origin", bare)
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		must(t, os.WriteFile(filepath.Join(req.Worktree, "implemented.txt"), []byte("product\n"), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.run(t, "completed", "")
	return r, bare
}

func testFrozenCheckFilesLanding(t *testing.T) {
	r, bare := readyProtectedLanding(t)
	git := fixtureGit(t, r.localFixture)
	caller := auth.LocalCaller()
	first, err := r.app.Land(r.ctx, caller, ports.LandRequest{TaskID: taskOne})
	must(t, err)
	landed := decode[ports.LandingReceipt](t, first.Detail)
	_, err = r.app.Cleanup(r.ctx, caller, ports.CleanupRequest{TaskID: taskOne, Confirm: true})
	must(t, err)
	cleaned, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if cleaned.WorktreeState != "removed" || cleaned.Product.RetainedCommit == nil || *cleaned.Product.RetainedCommit == landed.Head {
		t.Fatalf("fixture requires a different retention commit: %+v", cleaned.Product)
	}
	git(r.repo.Root, "switch", "-c", "wrong-retained-tree")
	git(r.repo.Root, "rm", "--", checkScript)
	git(r.repo.Root, "commit", "-m", "remove protected script")
	wrong := string(git(r.repo.Root, "rev-parse", "HEAD"))
	git(r.repo.Root, "switch", "main")
	must(t, os.WriteFile(filepath.Join(r.repo.Root, checkScript), []byte(changedCheck), 0600))
	git(r.repo.Root, "add", "--", checkScript)
	git(r.repo.Root, "commit", "-m", "later local commit")
	next := ports.GitOID(git(r.repo.Root, "rev-parse", "main"))
	request := ports.LandRequest{TaskID: taskOne, Push: true}
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json=json_set(product_json,'$.retained_commit',?) WHERE id=?", wrong, taskOne)
	_, err = r.app.Land(r.ctx, caller, request)
	requireCode(t, err, ports.ErrGuardrailViolation)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json=? WHERE id=?", string(cleaned.Product.Document), taskOne)
	originalRemote := string(git(bare, "rev-parse", "main"))
	witnessRef := "refs/ato/operator-landed/" + string(landed.Head) + "/refs/heads/main"
	git(r.repo.Root, "update-ref", witnessRef, string(next), string(landed.Head))
	_, err = r.app.Land(r.ctx, caller, request)
	requireCode(t, err, ports.ErrGuardrailViolation)
	if string(git(bare, "rev-parse", "main")) != originalRemote {
		t.Fatal("manual push sent a witness with different check files")
	}
	git(r.repo.Root, "update-ref", witnessRef, string(landed.Head), string(next))
	out, err := r.app.Land(r.ctx, caller, request)
	must(t, err)
	sent := decode[ports.LandingReceipt](t, out.Detail)
	if sent.Push != "pushed" || sent.Head != landed.Head || ports.GitOID(git(bare, "rev-parse", "main")) != landed.Head ||
		ports.GitOID(git(r.repo.Root, "rev-parse", "main")) != next {
		t.Fatalf("push did not use the original landing: first=%+v sent=%+v", landed, sent)
	}
}

func TestFrozenCheckFilesCompatibility(t *testing.T) {
	requireCheckFilesIntegration(t)
	t.Run("legacy", func(t *testing.T) {
		r, sentinel := newFrozenCheckFixture(t, false, false, 1)
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			must(t, os.WriteFile(filepath.Join(req.Worktree, checkScript), []byte(changedCheck), 0600))
			return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
		}
		row := r.run(t, "completed", "")
		var pretty bytes.Buffer
		must(t, json.Indent(&pretty, row.Spec.Document, "", "  "))
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET spec_json=? WHERE id=?", pretty.String(), taskOne)
		checks, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
		must(t, err)
		if row.Spec.CheckFiles != nil || len(checks) != 1 || checks[0].CheckFilesSHA256 != "" {
			t.Fatalf("legacy task gained a check manifest: %+v", checks)
		}
		digest, err := contract.CheckReceiptDigest(taskOne, checks[0].Criterion, checks[0].State, checks[0].Invocations)
		must(t, err)
		read, err := os.ReadFile(sentinel)
		must(t, err)
		if string(digest) != checks[0].Proof.ReceiptID || string(read) != "tampered check ran\n" {
			t.Fatalf("legacy check behavior changed: %v, %q", checks, read)
		}
	})
	for _, tamper := range []bool{false, true} {
		name := "DAG"
		if tamper {
			name = "DAG_integrated_tamper"
		}
		t.Run(name, func(t *testing.T) { testFrozenCheckFilesDAG(t, tamper) })
	}
	t.Run("DAG_conflict_with_protected_dependency", testFrozenCheckFilesConflictRepair)
}

func testFrozenCheckFilesConflictRepair(t *testing.T) {
	g, raw := prepareGitGraph(t, 2, "true", false, graphChild{name: "left"}, graphChild{name: "right"})
	git := fixtureGit(t, g.localFixture)
	seedCheckFiles(t, g.repo.Root)
	must(t, os.WriteFile(filepath.Join(g.repo.Root, checkScript), []byte("test -f left.txt\n"), 0600))
	must(t, os.WriteFile(filepath.Join(g.repo.Root, "collision.txt"), []byte("old-left\nold-right\n"), 0600))
	git(g.repo.Root, "add", ".")
	git(g.repo.Root, "commit", "-m", "repair baseline")
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	must(t, decoder.Decode(&doc))
	doc["base_ref"] = string(git(g.repo.Root, "rev-parse", "HEAD"))
	left := doc["children"].([]any)[0].(map[string]any)
	left["check_files"] = []string{}
	check := left["worker_contract"].(map[string]any)["acceptance"].([]any)[0].(map[string]any)
	sentinel := filepath.Join(g.root, "tampered-repair-check")
	check["checks"] = [][]string{{"/bin/sh", checkScript, sentinel}}
	data, err := contract.Encode(doc)
	must(t, err)
	def, err := g.executor.Codec.NormalizeParent(g.ctx, ports.SpecNormalization{
		Repository: g.repo, Source: ports.SpecSource{RepoAlias: g.repo.Alias, RawSpec: data},
	})
	must(t, err)
	started, err := g.authority.CreateParent(g.ctx, ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{
		Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "frozen-repair", Digest: def.Digest,
	}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: pointer("11111111-2222-3333-4444-555555555555")}})
	must(t, err)
	g.parentID = started.Task.ID
	t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", string(g.parentID))
	t.Setenv("ATO_CONFLICT_REPAIR_WORKER", "")
	must(t, os.Unsetenv("ATO_CONFLICT_REPAIR_WORKER"))
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		result, err := g.worker.RunWorker(ctx, req)
		if err != nil {
			return result, err
		}
		collision := "left\nold-right\n"
		if req.Dispatch.Run.Task.ChildName == "right" {
			collision = "old-left\nright\n"
			must(t, os.WriteFile(filepath.Join(req.Worktree, checkScript), []byte(changedCheck), 0600))
		}
		return result, os.WriteFile(filepath.Join(req.Worktree, "collision.txt"), []byte(collision), 0600)
	})
	g.tick(t)
	if len(g.launched) != 2 {
		t.Fatalf("fixture requires two parallel dependencies, got %d", len(g.launched))
	}
	for _, run := range g.launched {
		must(t, g.executor.Execute(g.ctx, run))
	}
	if p := g.tick(t); p.Final.State != "integration_conflict" || p.Final.RunID != nil {
		t.Fatalf("fixture did not produce the expected dependency conflict: %+v", p.Final)
	}
	p := g.tick(t)
	repair := p.Final.ConflictRepair
	if repair == nil || repair.State != "needs_input" || repair.Reason != "REPAIR_PROTECTED_CHECKS_UNSUPPORTED" ||
		repair.Checks != "" || p.Final.RunID != nil {
		t.Fatalf("repair did not stop before the protected check batch: %+v", repair)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("rewritten dependency check ran: %v", err)
	}
}

func testFrozenCheckFilesDAG(t *testing.T, tamper bool) {
	t.Helper()
	nodes := []graphChild{{name: "child", covers: true}}
	if !tamper {
		nodes = append(nodes, graphChild{name: "dependent", dependsOn: []string{"child"}})
	}
	g, raw := prepareGitGraph(t, 1, "true", false, nodes...)
	git := fixtureGit(t, g.localFixture)
	seedCheckFiles(t, g.repo.Root)
	git(g.repo.Root, "add", ".")
	git(g.repo.Root, "commit", "-m", "DAG test baseline")
	var doc map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	must(t, decoder.Decode(&doc))
	base := ports.GitOID(git(g.repo.Root, "rev-parse", "HEAD"))
	doc["base_ref"] = string(base)
	doc["check_files"] = []string{"scripts/helper.sh"}
	sentinel := filepath.Join(g.root, "final-check-executed")
	criterion := doc["worker_contract"].(map[string]any)["acceptance"].([]any)[0].(map[string]any)
	criterion["checks"] = [][]string{{"/bin/sh", checkScript, sentinel}, {"test", "-f", "child.txt"}}
	if !tamper {
		doc["children"].([]any)[1].(map[string]any)["check_files"] = []string{"scripts/helper.sh", checkScript}
	}
	data, err := contract.Encode(doc)
	must(t, err)
	def, err := g.executor.Codec.NormalizeParent(g.ctx, ports.SpecNormalization{
		Repository: g.repo, Source: ports.SpecSource{RepoAlias: g.repo.Alias, RawSpec: data},
	})
	must(t, err)
	started, err := g.authority.CreateParent(g.ctx, ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{
		Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "frozen-graph", Digest: def.Digest,
	}})
	must(t, err)
	g.parentID = started.Task.ID
	if tamper {
		g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
			result, err := g.worker.RunWorker(ctx, req)
			must(t, err)
			return result, os.WriteFile(filepath.Join(req.Worktree, checkScript), []byte(changedCheck), 0600)
		})
	}
	g.tick(t)
	child := g.launched[0]
	must(t, g.executor.Execute(g.ctx, child))
	g.tick(t)
	if !tamper {
		dependent := g.launched[len(g.launched)-1]
		if dependent.Task.ChildName != "dependent" || dependent.Frozen.Base == base ||
			dependent.Frozen.CheckFiles == nil || dependent.Frozen.CheckFiles.Base != base ||
			dependent.Frozen.CheckFilesDigest() != def.Spec.CheckFilesDigest() {
			t.Fatalf("dependent child lost its frozen files on rebase: %+v", dependent.Frozen.CheckFiles)
		}
		must(t, g.executor.Execute(g.ctx, dependent))
		snapshot, err := g.authority.Parent(g.ctx, g.parentID)
		must(t, err)
		index := slices.IndexFunc(snapshot.Children, func(child ports.ChildSnapshot) bool { return child.Task.ID == dependent.Task.ID })
		if index < 0 {
			t.Fatal("dependent child missing from the parent snapshot")
		}
		child := snapshot.Children[index]
		ex := ports.ChildExecution{Parent: g.parentID, Child: child, Manifest: *child.Manifest, Frozen: dependent.Frozen}
		checkChild := func(state string) {
			t.Helper()
			report, err := g.engine.Backend.QueryChild(g.ctx, ex)
			must(t, err)
			if report.State != state {
				t.Fatalf("child evidence state %s, want %s: %+v", report.State, state, report)
			}
		}
		checkChild("verified")
		updatePassed := func(value string) {
			for _, kind := range []string{"checks_finished", "verification_dispatch_resolved"} {
				fixtureSQL(t, g.localFixture, `UPDATE events SET detail_json=json_set(detail_json,'$.passed',json(?))
					WHERE task_id=? AND run_id=? AND kind=?`, value, dependent.Task.ID, dependent.RunID, kind)
			}
		}
		updatePassed("false")
		checkChild("blocked")
		updatePassed("true")
		checkChild("verified")
		g.tick(t)
	}
	final := g.launched[len(g.launched)-1]
	if final.Task.ChildName != parent.Final ||
		final.Frozen.CheckFiles == nil || final.Frozen.CheckFiles.Base != base ||
		final.Frozen.CheckFilesDigest() != def.Spec.CheckFilesDigest() {
		t.Fatalf("unexpected DAG verification bases: child=%s final=%s", child.Frozen.Base, final.Frozen.Base)
	}
	must(t, g.executor.Execute(g.ctx, final))
	row, err := g.store.Task(g.ctx, final.Task.ID)
	must(t, err)
	if tamper {
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) || row.Summary.Blocker == nil ||
			*row.Summary.Blocker != ports.ErrGuardrailViolation || row.Product != nil {
			t.Fatalf("integrated tamper passed final verification: %v, %v", row.Summary, err)
		}
	} else {
		read, err := os.ReadFile(sentinel)
		must(t, err)
		if string(read) != "checked\n" || g.tick(t).Status != "completed" {
			t.Fatalf("final command did not pass on the integrated candidate: %q", read)
		}
		checkFrozenParentStatus(t, g, g.launched[1], final)
	}
}

func checkFrozenParentStatus(t *testing.T, g *gitGraphFixture, dependent, final ports.RunPreparation) {
	t.Helper()
	trust := host.LocalTrust{Rows: g.store, Parents: g.authority, Repos: g.queries.Repos}
	g.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: g.authority, Auth: trust}}
	g.queries.Auth, g.gw.Backend.Authorizer, g.queries.Git = trust, trust, g.repoGit
	type member struct {
		ID     ports.TaskID `json:"task_id"`
		Checks []struct {
			State   string
			Receipt string `json:"receipt_id"`
		}
	}
	assertStatus := func(childState, finalState string) {
		t.Helper()
		reply := g.gw.Call(g.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(g.parentID)})
		requireReply(t, reply, "")
		status := decode[struct {
			Children []member
			Final    member `json:"final_acceptance"`
		}](t, reply.Data)
		i := slices.IndexFunc(status.Children, func(m member) bool { return m.ID == dependent.Task.ID })
		if i < 0 || status.Final.ID != final.Task.ID {
			t.Fatal("missing protected child or final verifier in parent status")
		}
		assertMember := func(m member, want string) {
			t.Helper()
			if len(m.Checks) != 1 || m.Checks[0].State != want || (m.Checks[0].Receipt != "") != (want == "passed") {
				t.Errorf("member %s: expected %s with receipts only for valid checks, got %+v", m.ID, want, m.Checks)
			}
		}
		assertMember(status.Children[i], childState)
		assertMember(status.Final, finalState)
	}
	assertStatus("passed", "passed")
	fixtureSQL(t, g.localFixture, `UPDATE events SET detail_json=json_set(detail_json,'$.passed',json('false'))
		WHERE task_id=? AND run_id=? AND kind IN ('checks_finished','verification_dispatch_resolved')`,
		dependent.Task.ID, dependent.RunID)
	assertStatus("pending", "passed")
	fixtureSQL(t, g.localFixture, `UPDATE checks SET receipt_id=? WHERE task_id=? AND run_id=?`,
		string(contract.SHA256([]byte("mismatched receipt"))), final.Task.ID, final.RunID)
	assertStatus("pending", "pending")
}
