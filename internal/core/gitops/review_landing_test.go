package gitops

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewLinkedMain(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	f := newLandingFixture(t)
	f.git("checkout", "-b", "topic")
	linked := filepath.Join(t.TempDir(), "linked")
	f.git("worktree", "add", linked, "main")
	if before, err := gitText(t.Context(), linked, nil, "status", "--porcelain"); err != nil || before != "" {
		t.Fatalf("precondition %q %v", before, err)
	}
	p, err := f.repo.PublishRefCAS(t.Context(), f.c)
	after, readErr := gitText(t.Context(), linked, nil, "status", "--porcelain")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err == nil && p.State == ports.EffectApplied && after != "" {
		t.Fatalf("applied landing left a previously clean main worktree with staged changes: %q", after)
	}
}

func TestReviewEmptyProductPush(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	repo, wt, spec := syntheticRepository(t, true)
	f := &landingFixture{t: t, repo: repo, wt: wt, root: wt.Task.Repository.Root}
	f.git("branch", "-M", "main")
	spec.Contract.PushOnCompletion = true
	f.repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
	f.prepare()
	if f.c.Commit != wt.Base {
		t.Fatal("expected no product changes")
	}
	bare := addBareOrigin(t, f.root)
	if _, err := sendLanding(t.Context(), wt.Task.Repository, ports.LandingPush{Target: "refs/heads/main", Head: wt.Base}, nil); err != nil {
		t.Fatal(err)
	}
	other := f.advance("unrelated")
	pub, err := f.repo.PublishRefCAS(t.Context(), f.c)
	head, readErr := gitText(t.Context(), bare, nil, "rev-parse", "main")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if head == other {
		t.Fatalf("empty product pushed subsequent unrelated commit: %s error=%v state=%v", head, err, pub.State)
	}
}

func TestReviewPushAfterLanding(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	f := newLandingFixture(t)
	spec, err := f.repo.FrozenSpec(t.Context(), f.wt.Task)
	if err != nil {
		t.Fatal(err)
	}
	spec.Contract.PushOnCompletion = true
	f.repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
	bare := addBareOrigin(t, f.root)
	if _, err := sendLanding(t.Context(), f.wt.Task.Repository, ports.LandingPush{Target: "refs/heads/main", Head: f.wt.Base}, nil); err != nil {
		t.Fatal(err)
	}
	var other string
	pub, err := f.repo.PublishWithFence(t.Context(), f.c, func(ctx context.Context) error {
		if other == "" && f.git("rev-parse", "main") == string(f.c.Commit) && f.git("for-each-ref", "--format=%(refname)", "refs/worktree/ato-pending-sync/") == "" {
			other = f.advance("local-only")
		}
		return nil
	})
	if other == "" {
		t.Fatal("expected branch to advance just after checkout sync")
	}
	head, readErr := gitText(t.Context(), bare, nil, "rev-parse", "main")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if head == other {
		t.Fatalf("sent later local-only commit %s instead of witnessed %s: err=%v state=%s", head, f.c.Commit, err, pub.State)
	}
}

func TestReviewPrimaryBehindFrozenBase(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("requires Git fixtures")
	}
	repo, old, spec := syntheticRepository(t, true)
	f := &landingFixture{t: t, repo: repo, wt: old, root: old.Task.Repository.Root}
	f.git("branch", "-M", "main")
	f.git("checkout", "-b", "upstream-tip")
	spec.Base = ports.GitOID(f.advance("required-library"))
	f.git("checkout", "main")
	task := old.Task
	task.ID = "task-abcdef0123456789abcdef0123456789"
	repo.FrozenSpec = func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }
	var err error
	f.wt, err = repo.Create(t.Context(), task, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(f.wt.Path, "required-library")); err != nil {
		t.Fatal(err)
	}
	f.write(f.wt.Path, "uses-library", "requires required-library\n")
	f.prepare()
	pub, err := repo.PublishRefCAS(t.Context(), f.c)
	if err != nil || pub.State != ports.EffectApplied {
		return
	}
	if f.git("ls-tree", "--name-only", "main", "--", "required-library") == "" {
		t.Fatalf("applied on outdated main without the frozen dependency, files on main: %s", f.git("ls-tree", "--name-only", "main"))
	}
}
