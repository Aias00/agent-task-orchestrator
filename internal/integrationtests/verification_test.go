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
