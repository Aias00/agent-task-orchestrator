package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestLandingCheckoutConflictEvidence(t *testing.T) {
	target := landingTarget{
		candidate: "0123456789012345678901234567890123456789",
		ref:       "refs/heads/main",
		head:      "1111111111111111111111111111111111111111",
		witness:   "2222222222222222222222222222222222222222",
	}
	for _, test := range []struct {
		name, category, recovery string
	}{
		{name: "target moved", category: landingConflictTargetMoved, recovery: "reconcile_landing_receipt"},
		{name: "dirty worktree", category: landingConflictDirty, recovery: "preserve_host_worktree"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := landingCheckoutConflict(target, test.category, "checkout conflict", "3333333333333333333333333333333333333333")
			var api *ports.APIError
			if !errors.As(err, &api) || api.Conflict == nil || api.Conflict.Category != test.category ||
				api.Conflict.Candidate != target.candidate || api.Conflict.TargetRef != target.ref ||
				api.Conflict.TargetHead != "3333333333333333333333333333333333333333" ||
				api.Conflict.Receipt == nil || api.Conflict.Recovery != test.recovery {
				t.Fatalf("checkout conflict evidence: %+v", err)
			}
		})
	}
	err := landingIndexRecoveryConflict(candidateIndexLockPrefix + string(target.candidate))
	var api *ports.APIError
	if !errors.As(err, &api) || api.Conflict == nil || api.Conflict.Category != landingConflictDirty || api.Conflict.Candidate != target.candidate {
		t.Fatalf("index recovery evidence: %+v", err)
	}
}

func TestManualEmptyProductStillRequiresEligibleMain(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	for _, scenario := range []string{"missing", "behind", "diverged", "symbolic", "linked", "eligible"} {
		t.Run(scenario, func(t *testing.T) {
			repo, wt, spec := syntheticRepository(t, false)
			root := wt.Task.Repository.Root
			f := landingFixture{t: t, repo: repo, wt: wt, root: root}
			f.git("branch", "-M", "main")
			parent := wt.Base
			bare := addBareOrigin(t, root)
			if _, err := sendLanding(t.Context(), wt.Task.Repository, ports.LandingPush{Target: "refs/heads/main", Head: parent}, nil); err != nil {
				t.Fatal(err)
			}
			tree := ports.GitOID(f.git("rev-parse", "main^{tree}"))
			base, err := commitTree(t.Context(), root, nil, tree, parent, "frozen base", true)
			if err != nil {
				t.Fatal(err)
			}
			f.git("checkout", "--detach")
			f.git("update-ref", branchRef(taskID(wt.Task)), string(base), string(parent))
			switch scenario {
			case "missing":
				f.git("branch", "-D", "main")
			case "behind":
				// main still names the parent of the frozen base.
			case "diverged":
				other, err := commitTree(t.Context(), root, nil, tree, parent, "diverged main", true)
				if err != nil {
					t.Fatal(err)
				}
				f.git("update-ref", "refs/heads/main", string(other), string(parent))
			case "symbolic":
				f.git("branch", "target", string(base))
				f.git("symbolic-ref", "refs/heads/main", "refs/heads/target")
			case "linked", "eligible":
				f.git("update-ref", "refs/heads/main", string(base), string(parent))
				if scenario == "linked" {
					f.git("worktree", "add", filepath.Join(t.TempDir(), "linked"), "main")
				}
			}
			spec.Base = base
			row := ports.TaskRecord{
				Summary: ports.TaskSummary{Task: wt.Task, State: "completed"}, Spec: spec, WorktreeState: "removed",
				Product: &ports.Product{
					ID: "product-0000000000000000000000000000000000000000000000000000000000000000", Base: base, RetainedCommit: &base,
					Run: ports.RunBinding{Task: wt.Task, RunID: "run-0123456789abcdef0123456789abcdef"},
				},
			}
			before := f.git("for-each-ref", "--format=%(refname) %(objectname)")
			out, err := repo.LandProduct(t.Context(), row, ports.LandRequest{TaskID: wt.Task.ID, Push: true}, func(ctx context.Context) error { return ctx.Err() })
			if scenario == "eligible" {
				if err != nil || out.Push != "skipped" || out.Head != base {
					t.Fatalf("eligible empty landing: %+v, %v", out, err)
				}
			} else {
				var api *ports.APIError
				if !errors.As(err, &api) || api.Code != ports.ErrHostGitConflict || out.Push != "" {
					t.Fatalf("ineligible empty landing: %+v, %v", out, err)
				}
			}
			if f.git("for-each-ref", "--format=%(refname) %(objectname)") != before ||
				f.git("--git-dir="+bare, "rev-parse", "main") != string(parent) {
				t.Fatal("empty landing updated local or remote refs")
			}
		})
	}
}

func TestLandingRecoversVacantTargetAfterCAS(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	const interrupted = 81
	ctx := t.Context()
	if root := os.Getenv("ATO_TEST_VACANT_LANDING_ROOT"); root != "" {
		commit := ports.GitOID(os.Getenv("ATO_TEST_VACANT_LANDING_COMMIT"))
		base := os.Getenv("ATO_TEST_VACANT_LANDING_BASE")
		target := landingTarget{ref: "refs/heads/main", candidate: commit,
			receiptRef: "refs/ato/landed/" + string(commit) + "/refs/heads/main"}
		err := withCheckoutLock(ctx, root, nil, target, func(files checkoutIndex) error {
			return files.withIndexLock(func() error {
				return (&Repository{}).withLandingWorktrees(ctx, root, filepath.Join(root, ".git"), target, func(held []*os.File, verify func() error) error {
					updates := fmt.Sprintf("update %s %s %s\ncreate %s %s\n", target.ref, commit, base, target.receiptRef, commit)
					return withPreparedRefs(ctx, root, nil, updates, append(held, files.dir), func(_ *os.File, commitRefs func() error) error {
						if err := verify(); err != nil {
							return err
						}
						if err := commitRefs(); err != nil {
							return err
						}
						os.Exit(interrupted)
						return nil
					})
				})
			})
		})
		t.Fatalf("missed interruption after CAS: %v", err)
	}
	f := newLandingFixture(t)
	f.git("checkout", "-b", "topic")
	linked := filepath.Join(t.TempDir(), "linked")
	f.git("worktree", "add", "--detach", linked, "topic")
	f.git("update-ref", f.c.Ref, string(f.c.Commit), string(f.c.Expected))
	if err := f.repo.recordLandingProtocol(f.wt, f.c); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(string(f.wt.Task.Repository.Key), "worktrees")
	before, err := os.Stat(registry)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLandingRecoversVacantTargetAfterCAS$")
	cmd.Env = append(os.Environ(), "ATO_TEST_VACANT_LANDING_ROOT="+f.root,
		"ATO_TEST_VACANT_LANDING_COMMIT="+string(f.c.Commit), "ATO_TEST_VACANT_LANDING_BASE="+string(f.c.Expected))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != interrupted {
		t.Fatalf("crash did not occur after CAS: %v, %s", err, out)
	}
	if f.git("rev-parse", "main") != string(f.c.Commit) || f.git("for-each-ref", "refs/worktree/ato-pending-sync") != "" {
		t.Fatal("fixture did not witness an unsynchronized-lock crash on an unoccupied branch")
	}
	for _, path := range []string{f.root, linked, f.wt.Path} {
		index, err := gitText(ctx, path, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Readlink(index + ".lock"); err != nil {
			t.Fatal(err)
		}
	}
	f.reconcile(ports.EffectPrepared)
	f.publish()
	f.reconcile(ports.EffectApplied)
	after, err := os.Stat(registry)
	if err != nil || before.Mode() != after.Mode() {
		t.Fatalf("registry permissions were not recovered: %v", err)
	}
	for _, path := range []string{f.root, linked, f.wt.Path} {
		f.write(path, "staged", "user change\n")
		if _, err := git(ctx, path, nil, nil, "add", "staged"); err != nil {
			t.Fatal(err)
		}
	}
	f.git("worktree", "add", filepath.Join(t.TempDir(), "main"), "main")
}

func TestLandingFencesConcurrentWorktreeCheckout(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	f := newLandingFixture(t)
	f.git("checkout", "-b", "topic")
	linked := filepath.Join(t.TempDir(), "linked")
	newTree := filepath.Join(t.TempDir(), "racing")
	f.git("worktree", "add", "--detach", linked, "topic")
	mainLock := filepath.Join(string(f.wt.Task.Repository.Key), "refs", "heads", "main.lock")
	attempted := false
	pub, err := f.repo.PublishWithFence(t.Context(), f.c, func(ctx context.Context) error {
		if _, err := os.Stat(mainLock); err != nil || attempted {
			return nil
		}
		attempted = true
		if _, err := git(ctx, f.root, nil, nil, "worktree", "add", newTree, "main"); err == nil {
			t.Fatal("linked checkout registered during the prepared CAS")
		}
		if _, err := git(ctx, linked, nil, nil, "symbolic-ref", "HEAD", "refs/heads/main"); err == nil {
			t.Fatal("linked HEAD switched during the prepared CAS")
		}
		return nil
	})
	if err != nil || pub.State != ports.EffectApplied || !attempted {
		t.Fatalf("vacant main was not safely updated: %+v %v, concurrent checkout attempted=%t", pub, err, attempted)
	}
	f.git("worktree", "add", newTree, "main")
	if status, err := gitText(t.Context(), newTree, nil, "status", "--porcelain"); err != nil || status != "" {
		t.Fatalf("later checkout should start clean: %q %v", status, err)
	}
}

func TestLandingRejectsDivergentOrGraftedBase(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	f := newLandingFixture(t)
	f.git("checkout", "--orphan", "unrelated")
	f.git("-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "commit", "-m", "unrelated root")
	f.git("branch", "-M", "main")
	f.assertConflict()
	grafts := f.git("rev-parse", "--path-format=absolute", "--git-path", "info/grafts")
	f.write(filepath.Dir(grafts), filepath.Base(grafts), f.git("rev-parse", "main")+" "+string(f.wt.Base)+"\n")
	f.assertConflict()
	f.git("checkout", "--detach", string(f.wt.Base))
	if err := os.Remove(grafts); err != nil {
		t.Fatal(err)
	}
	f.git("branch", "-f", "main", string(f.wt.Base))
	f.publish()
}

func TestLegacyPushReceiptForFallbackBranch(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	for _, branch := range []string{"release+local", "发布"} {
		t.Run(branch, func(t *testing.T) {
			f := newLandingFixture(t)
			f.git("branch", "-M", branch)
			spec, err := f.repo.FrozenSpec(t.Context(), f.wt.Task)
			if err != nil {
				t.Fatal(err)
			}
			spec.Contract.PushOnCompletion = true
			f.repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
			bare := addBareOrigin(t, f.root)
			f.publish() // The direct Git path writes a receipt without a SQLite intent.
			saved, err := f.repo.ReconcileRef(t.Context(), f.c)
			if err != nil || saved.State != ports.EffectApplied || saved.Landing == nil ||
				saved.Landing.Target != "refs/heads/"+branch || saved.Landing.Intent != "" || saved.Landing.Push != "pushed" {
				t.Fatalf("historical receipt was not reconciled: %+v, %v", saved.Landing, err)
			}
			head, err := gitText(t.Context(), bare, nil, "rev-parse", "refs/heads/"+branch)
			if err != nil || head != string(f.c.Commit) {
				t.Fatalf("wrong remote commit %s: %v", head, err)
			}
		})
	}
}

func TestOfflineStorageLandingStillFencesTaskHead(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	f := newLandingFixture(t)
	storage := &LocalWorktreeStorage{StateRoot: t.TempDir()}
	disk := filepath.Join(t.TempDir(), "external")
	target, err := storage.Initialize(disk)
	if err != nil {
		t.Fatal(err)
	}
	storage.Current = func() (WorktreeStorage, error) { return target, nil }
	f.repo.LocalStorage = storage
	other := f.wt.Task
	other.ID = "task-abc00000000000000000000000000001"
	name := string(other.ID)
	if _, err = storage.reserve(other, filepath.Join(f.repo.WorktreesDir, name)); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(disk, "worktrees", name)
	f.git("worktree", "add", "-b", ports.TaskBranch(other.ID), linked)
	f.git("worktree", "lock", "--reason", storageLockReason(target), linked)
	admin := filepath.Join(string(other.Repository.Key), "worktrees", name)
	if err := os.Rename(disk, disk+"-away"); err != nil {
		t.Fatal(err)
	}
	// A disconnected, user-locked checkout has no storage identity.
	f.write(admin, "locked", "user reservation\n")
	f.assertConflict()
	f.write(admin, "locked", storageLockReason(target)+"\n")
	// The matching lock alone must not let a missing checkout own main.
	f.write(admin, "HEAD", "ref: refs/heads/main\n")
	f.assertConflict()
	f.write(admin, "HEAD", "ref: refs/heads/"+ports.TaskBranch(other.ID)+"\n")
	checked := false
	pub, err := f.repo.PublishWithFence(t.Context(), f.c, func(ctx context.Context) error {
		if _, err := os.Stat(filepath.Join(string(other.Repository.Key), "refs", "heads", "main.lock")); err != nil || checked {
			return nil
		}
		for _, file := range []string{"HEAD.lock", "index.lock"} {
			if _, err := os.Lstat(filepath.Join(admin, file)); err != nil {
				t.Fatalf("missing offline checkout lock %s: %v", file, err)
			}
		}
		checked = true
		return nil
	})
	if err != nil || pub.State != ports.EffectApplied || !checked {
		t.Fatalf("publication state=%s locked=%v err=%v", pub.State, checked, err)
	}
	if err = os.Rename(disk+"-away", disk); err != nil {
		t.Fatal(err)
	}
	if got, err := gitText(t.Context(), linked, nil, "status", "--porcelain"); err != nil || got != "" {
		t.Fatalf("reconnected checkout changed: %q, %v", got, err)
	}
}
