package integrationtests

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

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
	store *sqlite.Local
}

func (r historicalChildRuntime) Inspect(ctx context.Context, b ports.TaskBinding) (ports.StatusView, bool, error) {
	row, run, err := r.store.WatchdogTarget(ctx, b.ID)
	if err != nil {
		return ports.StatusView{}, false, err
	}
	var current *ports.RunID
	if run != nil {
		current = &run.Binding.RunID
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
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoRoot,
					"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
				cmd.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("fixture git %v: %v\n%s%s", args, err, out, stderr.Bytes())
				}
				return strings.TrimSpace(string(out))
			}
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
