package integrationtests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type repairRaceRepository struct {
	*gitops.Repository
	beforeFirstPush func()
}

func (r *repairRaceRepository) PublishRefCAS(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	if before := r.beforeFirstPush; before != nil {
		r.beforeFirstPush = nil
		before()
	}
	return r.Repository.PublishRefCAS(ctx, c)
}

func TestConflictRecoveryChecksAndReviewsRemoteRace(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires isolated real Git repositories")
	}
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, retryOptIn,
		func(c map[string]any) { c["push_on_completion"] = true })
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	bare := filepath.Join(r.root, "remote.git")
	peer := filepath.Join(r.root, "peer")
	git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
	git(r.repo.Root, "remote", "add", "origin", bare)
	git(r.root, "clone", "--", bare, peer)

	var upstream string
	r.engine.Products = &repairRaceRepository{Repository: r.engine.Products.(*gitops.Repository), beforeFirstPush: func() {
		must(t, os.WriteFile(filepath.Join(peer, "app.py"), []byte("# upstream\n"), 0600))
		must(t, os.WriteFile(filepath.Join(peer, "upstream.py"), []byte("# preserve\n"), 0600))
		git(peer, "add", "app.py", "upstream.py")
		git(peer, "commit", "-m", "advance remote")
		upstream = string(git(peer, "rev-parse", "HEAD"))
		git(peer, "push", "origin", "main")
	}}
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		content := "# task\n"
		if r.workerCalls == 2 {
			data, err := os.ReadFile(filepath.Join(req.Worktree, "app.py"))
			must(t, err)
			if !strings.Contains(req.Prompt, "Resolve any text conflict markers") ||
				!strings.Contains(string(data), "<<<<<<<") || !strings.Contains(string(data), "# upstream") {
				t.Fatalf("provider did not receive the staged conflict: %q", data)
			}
			content = "# task and upstream\n"
		}
		must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte(content), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	checks, reviews := 0, 0
	r.onCheck = func(req ports.ExecRequest) int {
		checks++
		if checks == 2 {
			data, err := os.ReadFile(filepath.Join(req.Directory, "upstream.py"))
			must(t, err)
			if string(data) != "# preserve\n" {
				t.Fatalf("checks did not run on integrated tree: %q", data)
			}
		}
		return 0
	}
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		reviews++
		return regressionVerdict("approve")
	}
	var rejected ports.TaskRecord
	launches := 0
	r.engine.HostCheckLauncher = launchFunc{launch: func(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		var err error
		rejected, err = r.store.Task(ctx, taskOne)
		must(t, err)
		if prep.Kind != ports.RunResume || rejected.HostGit == nil || rejected.HostGit.Reason == nil ||
			*rejected.HostGit.Reason != ports.ErrLandingRepairRequired || rejected.HostGit.Candidate.Commit == "" || upstream == "" {
			t.Fatal("continuation did not start from the retained rejected publication")
		}
		if err := r.engine.Execute(ctx, prep); err != nil {
			return ports.LaunchReceipt{}, err
		}
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	row := r.run(t, "completed", "")
	if launches != 1 || rejected.Product == nil {
		t.Fatalf("expected one durable repair continuation, got %d", launches)
	}
	if row.Product.ID == rejected.Product.ID || row.Product.Run.RunID == rejected.Product.Run.RunID ||
		row.Spec.Digest != rejected.Spec.Digest || row.Spec.Base != rejected.Spec.Base || checks != 2 || reviews != 2 || r.workerCalls != 2 {
		t.Fatalf("repair did not create fresh verification: checks=%d reviews=%d workers=%d", checks, reviews, r.workerCalls)
	}
	git(bare, "merge-base", "--is-ancestor", upstream, "main")
	git(r.repo.Root, "merge-base", "--is-ancestor", string(rejected.HostGit.Candidate.Commit), row.Worktree.Ref)
	if got := string(git(bare, "show", "main:app.py")); got != "# task and upstream" {
		t.Fatalf("published tree differs from repaired product: %q", got)
	}
}

func TestLandingRepairUnresolvedTextIsBlocked(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires isolated real Git repositories")
	}
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	must(t, os.WriteFile(filepath.Join(r.repo.Root, "app.py"), []byte("# competing\n"), 0600))
	git(r.repo.Root, "add", "app.py")
	git(r.repo.Root, "commit", "-m", "competing change")
	upstream := string(git(r.repo.Root, "rev-parse", "HEAD"))
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 1 {
			return worker(req)
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.onCheck = func(ports.ExecRequest) int { t.Fatal("unresolved conflict reached checks"); return 1 }
	r.run(t, "blocked", ports.ErrLandingRepairBlocked)
	if r.workerCalls != 2 || string(git(r.repo.Root, "rev-parse", "main")) != upstream {
		t.Fatalf("repair stopped after %d workers, primary %q, original %q", r.workerCalls, git(r.repo.Root, "rev-parse", "main"), upstream)
	}
}
