package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

func workflowGit(t *testing.T, repoRoot string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoRoot,
		"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("fixture git %v: %v\n%s%s", args, err, out, stderr.Bytes())
	}
	return strings.TrimSpace(string(out))
}

type historicalLauncher struct {
	ports.RunLauncher
	calls int
}

func (l *historicalLauncher) Launch(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
	l.calls++
	return ports.LaunchReceipt{State: ports.EffectApplied}, nil
}

type historicalChildRuntime struct {
	parent.ChildRuntime
	store   *sqlite.Local
	attempt ports.Attempt
	owner   ports.OwnerID
}

func (r historicalChildRuntime) Inspect(ctx context.Context, b ports.TaskBinding) (ports.StatusView, bool, error) {
	row, run, err := r.store.WatchdogTarget(ctx, b.ID)
	if err != nil {
		return ports.StatusView{}, false, err
	}
	var current *ports.RunID
	if run != nil {
		current = &run.Binding.RunID
		run.Binding.Attempt = r.attempt
		if r.owner != "" {
			run.Binding.Owner = r.owner
		}
	}
	idle, err := r.store.RuntimeIdle(ctx, b.ID, current)
	return ports.StatusView{Run: run, Task: row.Summary}, idle, err
}

// Frozen Python LocalBackend.prepare writes the member row and checkout but
// owns the immutable manifest in the parent database.
func TestHistoricalLocalWorkflowReadmissionUsesAuthoritativeCheckpoint(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	for _, scenario := range []struct {
		name, parentBinding, branch string
		generation                  ports.Generation
		marker                      bool
		launches                    int
	}{
		{name: "proved", launches: 1},
		{name: "wrong parent manifest", parentBinding: strings.Repeat("0", 64)},
		{name: "wrong branch row", branch: "ato/unbound"},
		{name: "wrong generation", generation: 1, branch: "ato/unbound"},
		{name: "outstanding dispatch", marker: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := isolated(t)
			repoRoot := filepath.Join(root, "repo")
			must(t, os.Mkdir(repoRoot, 0o700))
			git := func(args ...string) string { return workflowGit(t, repoRoot, args...) }
			git("init")
			git("commit", "--allow-empty", "-m", "initial")
			base := ports.GitOID(git("rev-parse", "HEAD"))
			repo := ports.Repository{Root: repoRoot, Key: ports.RepoKey(filepath.Join(repoRoot, ".git"))}
			path := filepath.Join(root, "tasks.db")
			ctx, codec := t.Context(), contract.Codec{}
			must(t, sqlite.InitializeLocal(ctx, path))
			must(t, sqlite.InitializeParents(ctx, path))
			rows, err := sqlite.OpenLocal(ctx, path, codec, "synthetic", false)
			must(t, err)
			t.Cleanup(func() { must(t, rows.Close()) })
			authority, err := sqlite.OpenParents(ctx, path, codec, false)
			must(t, err)
			t.Cleanup(func() { must(t, authority.Close()) })
			workers := map[string]any{"base_ref": base, "repo": repo.Root, "repo_key": repo.Key,
				"worker_contract": map[string]any{"acceptance": []any{}}}
			spec, err := contract.Encode(map[string]any{"base_commit": base, "max_parallel": 1,
				"repo_root": repo.Root, "repo_key": repo.Key, "order": []string{"build"}, "parent": workers,
				"nodes": []any{map[string]any{"id": "build", "depends_on": []string{}, "spec": workers}}})
			must(t, err)
			before, err := authority.CreateParent(ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: spec},
				Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "historical", Digest: contract.SHA256(spec)}})
			must(t, err)
			checkpoint, err := record.Decode[record.Object](string(before.Document))
			must(t, err)
			child := before.Children[0].Task
			binding := before.Definition.Digest
			if scenario.parentBinding != "" {
				binding = ports.SHA256(scenario.parentBinding)
			}
			// Local Python omitted input_tree and stored the dependency list as
			// a frozen artifact copy. This leaf requires no upstream products.
			nodes := record.Get[map[string]record.Object](checkpoint, "nodes")
			must(t, nodes["build"].Set("state", "preparing"))
			must(t, nodes["build"].Set("generation", scenario.generation))
			must(t, nodes["build"].Set("manifest", map[string]any{"parent_spec_sha256": binding,
				"initial_base": base, "base_commit": base, "integration": nil, "dependencies": []any{}}))
			must(t, checkpoint.Set("nodes", nodes))
			after := before
			after.Document, err = contract.Encode(checkpoint)
			must(t, err)
			must(t, authority.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after}))
			// Install the old child row with no Go receipt or launch witness.
			worktrees := filepath.Join(root, "worktrees")
			must(t, os.Mkdir(worktrees, 0o700))
			childPath := filepath.Join(worktrees, string(child.ID))
			branch := "ato/" + string(child.ID)
			git("worktree", "add", "-b", branch, childPath, string(base))
			if scenario.branch != "" {
				branch = scenario.branch
			}
			row, err := rows.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
				Summary: ports.TaskSummary{Task: child}, Spec: before.Definition.Children[0].Spec,
				Worktree: &ports.Worktree{Task: child, Path: childPath, Ref: branch, Base: base},
				Origin:   ports.SubmissionOrigin{Kind: "child_task"}}})
			must(t, err)
			if scenario.marker {
				prior := ports.RunID("run-00000000000000000000000000000021")
				_, err := rows.PrepareRun(ctx, ports.RunPreparation{Task: child, RunID: prior, Kind: ports.RunInitial,
					ExpectedRowRevision: row.Revision, Frozen: row.Spec})
				must(t, err)
			}
			launcher := &historicalLauncher{}
			repository := &gitops.Repository{WorktreesDir: worktrees}
			engine := parent.NewLocalEngine(authority, parent.LocalBackend{Store: rows, Git: repository,
				Launcher: launcher, Runtime: historicalChildRuntime{store: rows}}, repository, nil)
			eventsBefore, err := rows.Events(ctx, child.ID, nil, 20)
			must(t, err)
			must(t, engine.TickLocal(ctx, before.Task.ID))
			current, err := authority.Parent(ctx, before.Task.ID)
			must(t, err)
			events, err := rows.Events(ctx, child.ID, nil, 20)
			must(t, err)
			if launcher.calls != scenario.launches {
				t.Fatalf("launches = %d, want %d", launcher.calls, scenario.launches)
			}
			if scenario.launches == 0 {
				if len(events) != len(eventsBefore) || current.Children[0].RunID != nil {
					t.Fatalf("rejected readmission changed task/run evidence: %+v %+v", events, current.Children[0])
				}
				return
			}
			if current.Children[0].State != "running" || current.Children[0].RunID == nil {
				t.Fatalf("parent failed to record the new launch: %+v", current.Children[0])
			}
			admissions := 0
			for _, event := range events {
				if event.Kind == "dependency_manifest" && strings.Contains(string(event.Detail), `"producer":"parent_readmission"`) {
					admissions++
				}
			}
			if admissions != 1 {
				t.Fatalf("expected one current readmission receipt: %+v", events)
			}
		})
	}
}

func TestGenerationCheckoutChecksAndHistoricalProductExport(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires explicit permission for temporary local Git processes")
	}
	f := newLocal(t)
	must(t, os.Mkdir(f.repo.Root, 0700))
	runGit := fixtureGit(t, f)
	runGit(f.repo.Root, "init")
	runGit(f.repo.Root, "commit", "--allow-empty", "-m", "fixture")
	base := ports.GitOID(runGit(f.repo.Root, "rev-parse", "HEAD"))
	gen := ports.Generation(1)
	child := ports.TaskBinding{ID: record.StableTaskID(taskOne, "build"), ParentID: pointer(taskOne),
		ChildName: "build", Kind: ports.ChildTask, Generation: &gen, Repository: f.repo}
	checkout := record.StableTaskID(taskOne, "execution/build/1")
	git := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"),
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		}}
	wt := ports.Worktree{Task: child, Base: base, Path: filepath.Join(git.WorktreesDir, string(checkout)), Ref: "ato/" + string(checkout)}
	wt.Task.LocalTaskID = &checkout
	runGit(f.repo.Root, "worktree", "add", "-b", wt.Ref, wt.Path, string(base))
	doc := ports.JSONDocument(`{"worker_contract":{"acceptance":[{"id":"fixture","kind":"command","checks":[["/usr/bin/true"]]}]}}`)
	spec := ports.FrozenSpec{Document: doc, Base: base, Digest: contract.SHA256(doc), Repo: f.repo}
	row, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: child},
		Spec: spec, Worktree: &wt, Origin: ports.SubmissionOrigin{Kind: "child_task"}}, Run: &ports.RunPreparation{Task: child, RunID: runOne, Kind: ports.RunInitial}})
	must(t, err)
	run := f.claim(t, child.ID, runOne)
	run.Task, run.Attempt = child, 1
	input, err := f.store.FreezeInputs(f.ctx, run)
	must(t, err)
	product, err := git.Snapshot(f.ctx, wt)
	must(t, err)
	checks := verification.Checks{Tasks: f.store, Tx: f.store, Products: git, Exec: platform.Executor{}, Env: []string{"PATH=/usr/bin:/bin"}}
	req := ports.CheckRequest{Binding: run, Worktree: wt, Criteria: row.Spec.Contract.Acceptance, Inputs: input, Snapshot: &product.ID}
	bad := req
	bad.Worktree.Task.LocalTaskID = pointer(taskTwo)
	_, err = checks.RunChecks(f.ctx, bad)
	requireCode(t, err, ports.ErrBindingChanged)
	set, err := checks.RunChecks(f.ctx, req)
	must(t, err)
	if !set.Passed || len(set.Receipts) != 1 {
		t.Fatalf("generation checks failed: %+v", set)
	}
	digest, err := contract.ProductChecksDigest([]string{set.Receipts[0].Proof.ReceiptID})
	must(t, err)
	// Install the settled Python product shape in the isolated fixture DB.
	saved, err := contract.Encode(map[string]any{"product_id": product.ID, "base": base, "worktree": wt.Path, "branch": wt.Ref,
		"checks_sha256": digest, "task_input": map[string]any{"run_id": runOne, "revision": input.Revision, "sha256": input.Digest}})
	must(t, err)
	db, err := sql.Open("sqlite", f.path)
	must(t, err)
	defer db.Close()
	_, err = db.Exec("UPDATE runs SET phase='settled',outcome='completed',settled_at=created_at+1 WHERE id=?", runOne)
	must(t, err)
	_, err = db.Exec("UPDATE tasks SET status='completed',product_json=? WHERE id=?", string(saved), child.ID)
	must(t, err)
	backend := parent.LocalBackend{Store: f.store, Git: git, Runtime: historicalChildRuntime{store: f.store, attempt: 1, owner: "fixture-owner"}}
	ex := ports.ChildExecution{Parent: taskOne, Frozen: row.Spec, Manifest: ports.IntegrationManifest{Base: base},
		Child: ports.ChildSnapshot{Task: child, Generation: gen, RunID: pointer(runOne)}}
	report, err := backend.QueryChild(f.ctx, ex)
	must(t, err)
	if report.State != "verified" || report.Run == nil || report.Product == nil ||
		report.Product.Run.Owner != "fixture-owner" || !reflect.DeepEqual(report.Product.Run, report.Run.Binding) {
		t.Fatalf("product did not retain the verified run binding: %+v", report)
	}
	artifact, err := backend.ExportChild(f.ctx, ex)
	must(t, err)
	if artifact.RunID != runOne || artifact.TaskID != child.ID || artifact.Generation != gen || artifact.ProductID != product.ID {
		t.Fatalf("incorrect export: %+v", artifact)
	}
	// Historical artifacts omitted generation and retained the logical-ID ref.
	ex.Child.Artifact = &artifact
	ex.Child.Document = ports.JSONDocument(`{"artifact":{}}`)
	prefix := "refs/ato/workflow-products/"
	legacyRef := prefix + string(child.ID) + "/" + string(artifact.ProductID)
	runGit(f.repo.Root, "update-ref", legacyRef, string(artifact.Commit))
	runGit(f.repo.Root, "update-ref", "-d", prefix+string(checkout)+"/"+string(artifact.ProductID))
	reused, err := backend.ExportChild(f.ctx, ex)
	must(t, err)
	if reused != artifact {
		t.Fatalf("incorrect historical export: %+v", reused)
	}
	runGit(f.repo.Root, "update-ref", "-d", legacyRef)
	_, err = backend.ExportChild(f.ctx, ex)
	requireCode(t, err, ports.ErrInvalidEvidence)
	backend.Runtime = historicalChildRuntime{store: f.store, attempt: 2}
	_, err = backend.ExportChild(f.ctx, ex)
	requireCode(t, err, ports.ErrProductChanged)
	backend.Runtime = historicalChildRuntime{store: f.store, attempt: 1}
	_, err = db.Exec("UPDATE tasks SET product_json=json_set(product_json,'$.task_input.run_id',?) WHERE id=?", runTwo, child.ID)
	must(t, err)
	_, err = backend.ExportChild(f.ctx, ex)
	requireCode(t, err, ports.ErrProductChanged)
}
