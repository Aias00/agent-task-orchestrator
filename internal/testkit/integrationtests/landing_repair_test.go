package integrationtests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

type repairRaceRepository struct {
	*gitops.Repository
	beforeFirstPush func()
}

func (r *repairRaceRepository) DeliverPublication(ctx context.Context, c ports.GitCandidate, p ports.PublicationPush, start bool) (*ports.LandingReceipt, error) {
	if before := r.beforeFirstPush; start && before != nil {
		r.beforeFirstPush = nil
		before()
	}
	return r.Repository.DeliverPublication(ctx, c, p, start)
}

func landingRepairAdapter(t *testing.T, root string, worker func(ports.ExecRequest)) provider.Adapter {
	t.Helper()
	executable := filepath.Join(root, "codex-landing-fixture")
	must(t, os.WriteFile(executable, []byte("#!/bin/sh\nexit 1\n"), 0700))
	return provider.Adapter{
		Exec: fixtureExec(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			if req.Role == ports.ProcessProbe {
				return fixtureCodexBatchHelp(), nil
			}
			worker(req)
			output := slices.Index(req.Argv, "-o")
			if output < 0 || output+1 >= len(req.Argv) {
				t.Fatal("Codex batch adapter omitted its result path")
			}
			err := os.WriteFile(req.Argv[output+1], []byte(`{"status":"completed","summary":"Fixture product","blocker":"","next_step":""}`), 0600)
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited}, err
		}),
		Config: provider.Config{Executables: map[ports.ProviderKind]string{ports.ProviderCodex: executable}, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + root}},
	}
}

func TestConflictRecoveryChecksAndReviewsRemoteRace(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, retryOptIn,
		func(c map[string]any) { c["push_on_completion"] = true })
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	bare := filepath.Join(r.root, "remote.git")
	peer := filepath.Join(r.root, "peer")
	git(r.root, "clone", "--bare", "--", r.repo.Root, bare)
	git(r.repo.Root, "remote", "add", "origin", bare)
	git(r.root, "clone", "--", bare, peer)
	dirtyPath := filepath.Join(r.repo.Root, "README.md")
	must(t, os.WriteFile(dirtyPath, []byte("# unrelated primary work\n"), 0600))

	var upstream string
	r.engine.Products = &repairRaceRepository{Repository: r.engine.Products.(*gitops.Repository), beforeFirstPush: func() {
		must(t, os.WriteFile(filepath.Join(peer, "app.py"), []byte("# upstream\n"), 0600))
		must(t, os.WriteFile(filepath.Join(peer, "upstream.py"), []byte("# preserve\n"), 0600))
		git(peer, "add", "app.py", "upstream.py")
		git(peer, "commit", "-m", "advance remote")
		upstream = string(git(peer, "rev-parse", "HEAD"))
		git(peer, "push", "origin", "main")
	}}
	r.engine.Workers[ports.ProviderCodex] = landingRepairAdapter(t, r.root, func(req ports.ExecRequest) {
		r.workerCalls++
		content := "# task\n"
		if r.workerCalls == 2 {
			data, err := os.ReadFile(filepath.Join(req.Directory, "app.py"))
			must(t, err)
			if !strings.Contains(string(req.Stdin), "Resolve any text conflict markers") ||
				!strings.Contains(string(req.Stdin), "temporary files only") ||
				!strings.Contains(string(data), "<<<<<<<") || !strings.Contains(string(data), "# upstream") {
				t.Fatalf("provider did not receive the staged conflict: %q", data)
			}
			content = "# task and upstream\n"
		}
		must(t, os.WriteFile(filepath.Join(req.Directory, "app.py"), []byte(content), 0600))
	})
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
	dirty, err := os.ReadFile(dirtyPath)
	must(t, err)
	if string(dirty) != "# unrelated primary work\n" {
		t.Fatalf("repair overwrote unrelated work in the primary checkout: %q", dirty)
	}
	outcome, err := r.store.ReadCompletionOutcome(r.ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &row.Product.Run.RunID})
	must(t, err)
	if row.HostGit.Candidate.Expected == row.Spec.Base || outcome.Commit != ports.NoticeStepPassed ||
		outcome.Landed != ports.NoticeStepPassed || outcome.Push != ports.NoticePushSent || outcome.CommitID != *row.HostGit.RefHead {
		t.Fatalf("repaired publication lost a bound delivery receipt: %+v", outcome)
	}
}

func TestLandingRepairUnresolvedTextIsBlocked(t *testing.T) {
	requireGitIntegration(t)
	t.Run("ordinary", func(t *testing.T) { unresolvedLanding(t, false) })
	t.Run("diff disabled by attributes", func(t *testing.T) { unresolvedLanding(t, true) })
}

func unresolvedLanding(t *testing.T, disableDiff bool) {
	t.Helper()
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
		if disableDiff {
			must(t, os.WriteFile(filepath.Join(req.Worktree, ".gitattributes"), []byte("app.py -diff\n"), 0600))
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.onCheck = func(ports.ExecRequest) int { t.Fatal("unresolved conflict reached checks"); return 1 }
	r.run(t, "blocked", ports.ErrLandingRepairBlocked)
	if r.workerCalls != 2 || string(git(r.repo.Root, "rev-parse", "main")) != upstream {
		t.Fatalf("repair stopped after %d workers, primary %q, original %q", r.workerCalls, git(r.repo.Root, "rev-parse", "main"), upstream)
	}
}

func TestLandingRepairBudgetAcrossRestarts(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil, retryOptIn, func(c map[string]any) {
		c["push_on_completion"], c["max_attempts"] = true, 1
	})
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	remote, peer := filepath.Join(r.root, "remote.git"), filepath.Join(r.root, "peer")
	git(r.root, "clone", "--bare", "--", r.repo.Root, remote)
	git(r.root, "clone", "--", remote, peer)
	git(r.repo.Root, "remote", "add", "origin", remote)

	advance := func(content string) {
		must(t, os.WriteFile(filepath.Join(peer, "app.py"), []byte(content), 0600))
		git(peer, "add", "app.py")
		git(peer, "commit", "-m", "competing change")
		git(peer, "push", "origin", "main")
	}
	repo := r.engine.Products.(*gitops.Repository)
	r.engine.Products = &repairRaceRepository{Repository: repo, beforeFirstPush: func() { advance("# upstream first\n") }}
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		content := "# task\n"
		if r.workerCalls == 2 {
			if !strings.Contains(req.Prompt, "Resolve any text conflict markers") {
				t.Fatal("repair worker did not receive conflict instructions")
			}
			content = "# upstream first plus task\n"
		}
		must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte(content), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	var launches, checks int
	r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
	r.engine.HostCheckLauncher = launchFunc{launch: func(ctx context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		restarted, reopened := *r.engine, *repo
		products := &restarted.Products
		*products = &reopened
		if launches == 1 {
			*products = &repairRaceRepository{Repository: &reopened, beforeFirstPush: func() { advance("# upstream second\n") }}
		}
		return ports.LaunchReceipt{State: ports.EffectApplied}, restarted.Execute(ctx, prep)
	}}
	r.run(t, "blocked", ports.ErrLandingRepairBlocked)
	notices, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(notices) == 0 {
		t.Fatal("missing landing repair notice")
	}
	requireActionableBody(t, notices[len(notices)-1].Body, "落地修复次数已耗尽", "预算")
	if launches != 2 || r.workerCalls != 2 || checks != 2 {
		t.Fatalf("budget was reset across runs: launches=%d workers=%d checks=%d", launches, r.workerCalls, checks)
	}
	if got := string(git(remote, "show", "main:app.py")); got != "# upstream second" {
		t.Fatalf("remote history was overwritten after the repair budget: %q", got)
	}
}

func TestLandingRepairSelectsCurrentPrimary(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	base := string(r.prep.Frozen.Base)
	git(r.repo.Root, "branch", "old-primary", base)
	git(r.repo.Root, "update-ref", "refs/ato/landed/"+base+"/refs/heads/old-primary", base)
	row := r.run(t, "completed", "")
	if string(git(r.repo.Root, "rev-parse", "main")) != string(row.HostGit.Candidate.Commit) ||
		string(git(r.repo.Root, "rev-parse", "old-primary")) != base || r.workerCalls != 1 {
		t.Fatal("new publication selected another task's historical primary")
	}
}
