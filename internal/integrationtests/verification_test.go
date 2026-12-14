package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type changingProduct struct {
	ports.Products
	id ports.ProductID
}

func (p *changingProduct) Snapshot(_ context.Context, w ports.Worktree) (ports.Product, error) {
	return ports.Product{ID: p.id, Base: w.Base, Branch: w.Ref}, nil
}

func TestC12HostChecksRecordExecutionWithoutApprovingDrift(t *testing.T) {
	f := newLocal(t)
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[{"id":"fixture","kind":"command","checks":[["fixture-check","literal $TOKEN"]]}]}}`)
	base := ports.GitOID(strings.Repeat("1", 40))
	spec := ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: base}
	wt := ports.Worktree{Task: binding, Path: filepath.Join(f.root, "worktree"), Ref: "ato/" + string(taskOne), Base: base}
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt},
		Run: &ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: spec}})
	must(t, err)
	b := f.claim(t, taskOne, runOne)
	b.Attempt = 1
	row, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	inputs, err := f.store.FreezeInputs(f.ctx, b)
	must(t, err)
	id := ports.ProductID("product-" + strings.Repeat("a", 64))
	products := &changingProduct{id: id}
	calls := 0
	checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: products, Env: []string{"ATO_FIXTURE_TOKEN=private-fixture-secret", "COPY=private-fixture-secret"},
		TransportCredentialNames: []string{"ATO_FIXTURE_TOKEN"}, Exec: fixtureExec(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			calls++
			if !slices.Equal(r.Argv, []string{"fixture-check", "literal $TOKEN"}) || len(r.Env) != 0 || r.Role != ports.ProcessCheck || r.Directory != wt.Path {
				t.Fatalf("bad host check request: %+v", r)
			}
			products.id = ports.ProductID("product-" + strings.Repeat("b", 64))
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited, Stdout: []byte("private-fixture-secret")}, nil
		})}
	req := ports.CheckRequest{Binding: b, Worktree: wt, Snapshot: &id, Inputs: inputs, Criteria: row.Spec.Contract.Acceptance}
	forged := req
	forged.Criteria = []ports.Criterion{{ID: "forged", Kind: ports.CommandCriterion, Checks: [][]string{{"unfrozen"}}}}
	_, err = checks.RunChecks(f.ctx, forged)
	requireCode(t, err, ports.ErrBindingChanged)
	got, err := checks.RunChecks(f.ctx, req)
	requireCode(t, err, ports.ErrProductChanged)
	if calls != 1 || got.Passed || len(got.Receipts) != 1 {
		t.Fatalf("invalid check batch: %+v calls=%d", got, calls)
	}
	records, err := f.store.CurrentChecks(f.ctx, taskOne, &b.RunID)
	must(t, err)
	if len(records) != 1 || records[0].State != "passed" || records[0].Proof.Binding.ProductID != nil || len(records[0].Invocations) != 1 ||
		strings.Contains(records[0].Excerpt, "private-fixture-secret") {
		t.Fatalf("wrong durable check evidence: %+v", records)
	}
	_, err = f.store.RequestStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &b.RunID})
	must(t, err)
	_, err = checks.RunChecks(f.ctx, req)
	requireCode(t, err, ports.ErrStopped)
	if calls != 1 {
		t.Fatal("late check crossed STOP")
	}
}

type publishedRecheckCheckout struct {
	ports.Worktrees
	ports.Products
	id                 ports.ProductID
	reads, driftOnRead int
}

func (*publishedRecheckCheckout) Verify(_ context.Context, w ports.Worktree) (ports.Worktree, error) {
	return w, nil
}

func (p *publishedRecheckCheckout) Snapshot(_ context.Context, w ports.Worktree) (ports.Product, error) {
	return ports.Product{ID: p.id, Base: w.Base, Branch: w.Ref}, nil
}

func (*publishedRecheckCheckout) Diff(context.Context, ports.Worktree, bool) (ports.DiffView, error) {
	return ports.DiffView{}, nil
}

func (p *publishedRecheckCheckout) ReconcileRef(_ context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	p.reads++
	if p.reads == p.driftOnRead {
		return ports.GitPublication{State: ports.EffectPrepared, RefHead: &c.Expected}, nil
	}
	return ports.GitPublication{State: ports.EffectApplied, RefHead: &c.Commit}, nil
}

func TestLocalRecheckSettlesAgainstOriginalPublication(t *testing.T) {
	f := newLocal(t)
	base, tree, commit := ports.GitOID(strings.Repeat("1", 40)), ports.GitOID(strings.Repeat("2", 40)), ports.GitOID(strings.Repeat("3", 40))
	checkout := &publishedRecheckCheckout{id: ports.ProductID("product-" + strings.Repeat("a", 64))}
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[],"commit_on_completion":true}}`)
	spec := ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: base}
	wt := ports.Worktree{Task: binding, Path: filepath.Join(f.root, "worktree"), Ref: "ato/" + string(taskOne), Base: base}
	_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt}})
	must(t, err)
	receipt, err := contract.Encode(map[string]any{
		"state": "completed", "run_id": runOne, "verified_run_id": runOne, "spec_sha256": spec.Digest,
		"branch": wt.Ref, "base_commit": base, "product_id": checkout.id, "expected_ref": base,
		"tree": tree, "candidate_commit": commit, "commit": commit,
	})
	must(t, err)
	product, err := contract.Encode(map[string]any{"product_id": checkout.id, "run_id": runOne, "base": base,
		"branch": wt.Ref, "commit": commit, "tree": tree, "host_finalization": receipt})
	must(t, err)
	caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
	f.app.Worktrees = checkout
	executor := &runtime.Executor{Rows: f.store, Runs: f.store, Material: f.store, Verify: f.store,
		Worktrees: checkout, Products: checkout, Inspector: f.process, Locks: platform.Locks{},
		Checks: runtime.HostChecks{Products: checkout}, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime")}
	f.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		return ports.LaunchReceipt{State: ports.EffectApplied}, executor.Execute(ctx, p)
	}}
	_, err = f.app.Recheck(f.ctx, caller, ports.RecheckRequest{TaskID: taskOne})
	requireCode(t, err, ports.ErrNotResumable)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked',product_json=json_set(?, '$.host_finalization.state', 'pending') WHERE id=?", string(product), taskOne)
	_, err = f.app.Recheck(f.ctx, caller, ports.RecheckRequest{TaskID: taskOne})
	requireCode(t, err, ports.ErrNotResumable)
	fixtureSQL(t, f, "UPDATE tasks SET status='completed',product_json=? WHERE id=?", string(product), taskOne)
	for _, tc := range []struct {
		checksOnly bool
		drift      bool
	}{
		{checksOnly: true},
		{},
		{drift: true},
	} {
		wantState := ports.TaskState("completed")
		wantReads := checkout.reads + 2
		if tc.drift {
			checkout.driftOnRead = wantReads
			wantState = "blocked"
		}
		result, err := f.app.Recheck(f.ctx, caller, ports.RecheckRequest{TaskID: taskOne, ChecksOnly: tc.checksOnly})
		must(t, err)
		current, err := f.store.Task(f.ctx, taskOne)
		must(t, err)
		if current.Summary.State != wantState || current.Product == nil || current.Product.ID != checkout.id || checkout.reads != wantReads {
			t.Fatalf("recheck did not settle against the original product: state=%s reads=%d result=%s", current.Summary.State, checkout.reads, result.Detail)
		}
		saved := decode[map[string]json.RawMessage](t, current.Product.Document)["host_finalization"]
		if !bytes.Equal(saved, receipt) {
			t.Fatalf("original publication receipt changed: %s", saved)
		}
		if !tc.drift && (result.RunID == nil || current.Product.Run.RunID != *result.RunID) {
			t.Fatalf("product checks did not retain recheck provenance: %s", result.Detail)
		}
		if tc.drift && (current.Summary.Blocker == nil || *current.Summary.Blocker != ports.ErrHostGitConflict) {
			t.Fatalf("ref drift did not settle with the expected reason: %s", result.Detail)
		}
	}
}

func fixtureGit(t *testing.T, f *localFixture) func(string, ...string) []byte {
	t.Helper()
	return func(dir string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(f.ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "HOME=" + f.root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@invalid", "GIT_TEMPLATE_DIR="}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %q: %v %s%s", args, err, out, stderr.String())
		}
		return bytes.TrimSpace(out)
	}
}

// Opt in to a host Git process. Every path, object and ref belongs to this fixture.
func TestC13GitCASAndRESTDiff(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires explicit permission for temporary local Git processes")
	}
	f := newLocal(t)
	must(t, os.MkdirAll(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
	must(t, os.WriteFile(filepath.Join(f.repo.Root, "file"), []byte("fixture\n"), 0600))
	git(f.repo.Root, "add", "file")
	git(f.repo.Root, "commit", "-m", "base")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	b := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	doc := json.RawMessage(`{"worker_contract":{"acceptance":[],"commit_on_completion":true}}`)
	spec := ports.FrozenSpec{Repo: f.repo, Base: base, Document: doc, Digest: contract.SHA256(doc), Contract: ports.WorkerContract{CommitOnCompletion: true}}
	r := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	wt, err := r.Create(f.ctx, b, spec)
	must(t, err)
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Spec: spec, Worktree: &wt}})
	must(t, err)
	f.queries.Git = r
	must(t, os.WriteFile(filepath.Join(wt.Path, "binary"), []byte{0, 255, 4}, 0700))
	must(t, os.Symlink("file", filepath.Join(wt.Path, "link")))
	git(wt.Path, "update-index", "--add", "--cacheinfo", "160000,"+string(base)+",gitlink")
	got := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(taskOne)+"/diff?stat=true", "", ""))
	requireReply(t, got, "")
	if !bytes.Contains(got.Data, []byte(`"binary"`)) || !bytes.Contains(got.Data, []byte(`"link"`)) {
		t.Fatalf("missing diff paths: %s", got.Data)
	}
	product, err := r.Snapshot(f.ctx, wt)
	must(t, err)
	product.Run = ports.RunBinding{Task: b, RunID: runOne}
	candidate, err := r.PrepareCommit(f.ctx, wt, ports.GitCandidate{Run: product.Run, Product: product})
	must(t, err)
	before, err := r.ReconcileRef(f.ctx, candidate)
	must(t, err)
	if before.State != ports.EffectPrepared {
		t.Fatalf("ref moved before publication: %+v", before)
	}
	tree := string(git(f.repo.Root, "ls-tree", string(candidate.Commit)))
	for _, entry := range []string{"100755 blob", "120000 blob", "160000 commit"} {
		if !strings.Contains(tree, entry) {
			t.Fatalf("missing mode %q in %s", entry, tree)
		}
	}
	_, err = r.PublishRefCAS(f.ctx, candidate)
	must(t, err)
	// Discard the receipt as if the process died after updating the ref.
	after, err := r.ReconcileRef(f.ctx, candidate)
	must(t, err)
	if after.State != ports.EffectApplied || after.RefHead == nil || *after.RefHead != candidate.Commit {
		t.Fatalf("lost publication witness: %+v", after)
	}
	foreign := string(git(f.repo.Root, "commit-tree", string(candidate.Tree), "-p", string(candidate.Commit), "-m", "foreign fixture update"))
	git(f.repo.Root, "update-ref", candidate.Ref, foreign, string(candidate.Commit))
	_, _ = r.PublishRefCAS(f.ctx, candidate)
	if head := string(git(f.repo.Root, "rev-parse", candidate.Ref)); head != foreign {
		t.Fatalf("stale CAS moved foreign ref to %s", head)
	}
}

func TestLandCompletedStandaloneCLI(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires ATO_INTEGRATION_GIT=1")
	}
	f := newLocal(t)
	git := fixtureGit(t, f)
	bare := filepath.Join(f.root, "origin.git")
	git(f.root, "init", "--bare", "--template=", bare)
	git(f.root, "init", "-b", "main", "--template=", f.repo.Root)
	git(f.repo.Root, "remote", "add", "origin", "file://"+bare)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	doc := json.RawMessage(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Repo: f.repo, Base: base, Document: doc, Digest: contract.SHA256(doc)}
	repo := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"), FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	wt, err := repo.Create(f.ctx, binding, spec)
	must(t, err)
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: spec, Worktree: &wt}, Run: &ports.RunPreparation{Task: binding, RunID: runOne, Kind: ports.RunInitial, Frozen: spec}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(wt.Path, "verified"), []byte("operator landing\n"), 0600))
	product, err := repo.Snapshot(f.ctx, wt)
	must(t, err)
	raw, err := json.Marshal(map[string]any{"product_id": product.ID, "run_id": runOne, "base": base})
	must(t, err)
	fixtureSQL(t, f, "UPDATE tasks SET status='completed',product_json=? WHERE id=?", string(raw), taskOne)
	fixtureSQL(t, f, "UPDATE runs SET phase='settled',outcome='completed',settled_at=created_at WHERE id=?", runOne)
	f.app.Worktrees, f.app.Products, f.app.Locks = repo, repo, platform.Locks{}
	var out bytes.Buffer
	opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app}, Out: &out, Err: &out}
	code := cli.Run(f.ctx, opts, []string{"project", "land", string(taskOne), "--push"})
	if code != 0 {
		t.Fatal(out.String())
	}
	receipt := decode[envelope.Result](t, out.Bytes())
	requireReply(t, receipt, "")
	if !bytes.Equal(git(f.repo.Root, "rev-parse", "main"), git(bare, "rev-parse", "main")) || string(git(bare, "show", "main:verified")) != "operator landing" {
		t.Fatal("landed product differs from remote main")
	}
}

// Exercise the host check writer and settlement before the operator lands the product.
func settleCheckedLanding(t *testing.T, f *localFixture, products ports.Products, wt ports.Worktree) ports.Product {
	t.Helper()
	run := f.claim(t, wt.Task.ID, runOne)
	run.Attempt = 1
	inputs, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	product, err := products.Snapshot(f.ctx, wt)
	must(t, err)
	row, err := f.store.Task(f.ctx, wt.Task.ID)
	must(t, err)
	checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: products, Exec: platform.Executor{}, Env: []string{"PATH=/usr/bin:/bin"}}
	set, err := checks.RunChecks(f.ctx, ports.CheckRequest{Binding: run, Worktree: wt, Snapshot: &product.ID, Inputs: inputs, Criteria: row.Spec.Contract.Acceptance})
	must(t, err)
	if !set.Passed || len(set.Receipts) != 1 {
		t.Fatalf("expected a passing host check: %+v", set)
	}
	product.ChecksSHA256, err = contract.ProductChecksDigest([]string{set.Receipts[0].Proof.ReceiptID})
	must(t, err)
	product.Run = run
	doc := map[string]any{"product_id": product.ID, "base": wt.Base, "run_id": run.RunID, "checks_sha256": product.ChecksSHA256}
	if inputs.Revision > 0 {
		product.InputRevision, product.InputSHA256 = &inputs.Revision, &inputs.Digest
		doc["task_input"] = map[string]any{"revision": inputs.Revision, "sha256": inputs.Digest, "run_id": run.RunID}
	}
	product.Document, err = json.Marshal(doc)
	must(t, err)
	row, err = f.store.Task(f.ctx, wt.Task.ID)
	must(t, err)
	reason := ports.ErrorCode("REVIEW_CHANGES_REQUESTED")
	_, err = f.store.SettleRun(f.ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, ExpectedInputs: inputs, State: "blocked", Reason: &reason, Product: &product})
	must(t, err)
	return product
}

func TestLandForceReviewCLI(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires ATO_INTEGRATION_GIT=1")
	}
	for _, state := range []string{"blocked", "stopped", "new-input", "stopped-new-input", "covered-input"} {
		t.Run(state, func(t *testing.T) {
			f := newLocal(t)
			git := fixtureGit(t, f)
			git(f.root, "init", "-b", "main", "--template=", f.repo.Root)
			git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
			base := ports.GitOID(git(f.repo.Root, "rev-parse", "main"))
			stopped := state == "stopped" || state == "stopped-new-input"
			doc, err := json.Marshal(map[string]any{"schema_version": 1, "worker_contract": map[string]any{
				"acceptance":           []ports.Criterion{{ID: "test", Kind: ports.CommandCriterion, Checks: [][]string{{"grep", "-qx", "checked content", "verified"}}}},
				"commit_on_completion": stopped,
			}})
			must(t, err)
			spec := ports.FrozenSpec{Repo: f.repo, Base: base, Document: doc, Digest: contract.SHA256(doc)}
			spec.Contract.CommitOnCompletion = stopped
			repo := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"), FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
			task := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
			wt, err := repo.Create(f.ctx, task, spec)
			must(t, err)
			_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: spec, Worktree: &wt}, Run: &ports.RunPreparation{Task: task, RunID: runOne, Kind: ports.RunInitial, Frozen: spec}})
			must(t, err)
			if state == "covered-input" {
				_, err := f.store.AppendInput(f.ctx, task, "fixture", ports.OriginCLI, ports.InputAddRequest{
					Text: "Deliver the checked content.", Mutation: ports.Mutation{Key: new(ports.RequestKey("covered-input"))},
				})
				must(t, err)
			}
			file := filepath.Join(wt.Path, "verified")
			must(t, os.WriteFile(file, []byte("checked content"), 0600))
			product := settleCheckedLanding(t, f, repo, wt)
			if stopped {
				stop := ports.StopRequest{TaskID: taskOne, ExpectedRun: &product.Run.RunID}
				_, err = f.store.RequestStop(f.ctx, stop)
				must(t, err)
				must(t, f.store.SettleStop(f.ctx, stop, ports.ProcessExited))
			}
			f.app.Worktrees, f.app.Products, f.app.Locks = repo, repo, platform.Locks{}
			land := func(want ports.ErrorCode, flags ...string) {
				t.Helper()
				var out bytes.Buffer
				opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app}, Out: &out, Err: &out}
				cli.Run(f.ctx, opts, append([]string{"project", "land", string(taskOne)}, flags...))
				requireReply(t, decode[envelope.Result](t, out.Bytes()), want)
				if want != "" && ports.GitOID(git(f.repo.Root, "rev-parse", "main")) != base {
					t.Fatal("rejected landing advanced main")
				}
			}
			if state == "covered-input" {
				row, err := f.store.Task(f.ctx, taskOne)
				must(t, err)
				bound := ports.InputSnapshot{Revision: *product.InputRevision, Digest: contract.SHA256([]byte("unrelated"))}
				if lease, err := f.store.LockLandingInputs(f.ctx, row, &bound); err == nil {
					lease.Release()
					t.Fatal("accepted a different input digest at the same revision")
				} else {
					requireCode(t, err, ports.ErrInputPending)
				}
				bound.Digest = *product.InputSHA256
				lease, err := f.store.LockLandingInputs(f.ctx, row, &bound)
				must(t, err)
				func() {
					defer lease.Release()
					_, err = f.store.AppendInput(f.ctx, task, "fixture", ports.OriginCLI, ports.InputAddRequest{
						Text: "Concurrent input.", Mutation: ports.Mutation{Key: new(ports.RequestKey("during-land"))},
					})
					requireCode(t, err, ports.ErrBusy)
					replay, err := f.store.AppendInput(f.ctx, task, "fixture", ports.OriginCLI, ports.InputAddRequest{
						Text: "Deliver the checked content.", Mutation: ports.Mutation{Key: new(ports.RequestKey("covered-input"))},
					})
					must(t, err)
					if replay.Revision != 1 {
						t.Fatal("replay changed the input prefix")
					}
				}()
			}
			if state == "new-input" || state == "stopped-new-input" {
				key := ports.RequestKey("later-input")
				input, err := f.app.InputAdd(f.ctx, auth.LocalCaller(), ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}, Text: "Do not ship the previous result. Update the fixture first."})
				must(t, err)
				if input.Revision != 1 {
					t.Fatal("expected a pending input revision")
				}
				land(ports.ErrInputPending, "--force-review")
				return
			}
			land(ports.ErrChecksRequired)
			fixtureSQL(t, f, "UPDATE tasks SET worktree_state='removed' WHERE id=?", taskOne)
			land(ports.ErrChecksRequired, "--force-review")
			fixtureSQL(t, f, "UPDATE tasks SET worktree_state='present' WHERE id=?", taskOne)
			fixtureSQL(t, f, "UPDATE checks SET state='failed' WHERE run_id=?", runOne)
			land(ports.ErrChecksRequired, "--force-review")
			fixtureSQL(t, f, "UPDATE checks SET state='passed',attempt=2 WHERE run_id=?", runOne)
			land(ports.ErrChecksRequired, "--force-review")
			fixtureSQL(t, f, "UPDATE checks SET attempt=1,product_id=NULL WHERE run_id=?", runOne)
			land(ports.ErrChecksRequired, "--force-review")
			fixtureSQL(t, f, "UPDATE checks SET product_id=? WHERE run_id=?", product.ID, runOne)
			must(t, os.WriteFile(file, []byte("unchecked drift"), 0600))
			land(ports.ErrProductChanged, "--force-review")
			must(t, os.WriteFile(file, []byte("checked content"), 0600))
			land("", "--force-review")
			if got := string(git(f.repo.Root, "show", "main:verified")); got != "checked content" {
				t.Fatalf("unexpected landed content %q", got)
			}
		})
	}
}
