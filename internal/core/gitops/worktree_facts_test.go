package gitops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveWorktreeFactsAreNarrowAndReadOnly(t *testing.T) {
	t.Setenv("ATO_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	r, wt, spec := syntheticRepository(t, false)
	ctx := context.Background()
	run := func(root string, args ...string) {
		t.Helper()
		env := append(append([]string{}, gitEnvironment...),
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@local", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@local")
		if _, err := git(ctx, root, env, nil, args...); err != nil {
			t.Fatalf("synthetic Git %v: %v", args, err)
		}
	}
	run(spec.Repo.Root, "update-ref", "refs/remotes/origin/main", string(spec.Base))
	run(spec.Repo.Root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	candidate := filepath.Join(filepath.Dir(spec.Repo.Root), "candidate")
	run(spec.Repo.Root, "worktree", "add", "--detach", candidate, string(spec.Base))
	run(wt.Path, "commit", "--allow-empty", "-m", "unmerged work")
	run(spec.Repo.Root, "worktree", "lock", "--reason", "private-lock-reason", wt.Path)
	if err := os.WriteFile(filepath.Join(wt.Path, "private-untracked-name"), []byte("private-data"), 0600); err != nil {
		t.Fatal(err)
	}
	facts, err := r.InspectWorktrees(ctx, spec.Repo, func(_ context.Context, path, branch string) (string, string) {
		if path != wt.Path || branch != wt.Ref {
			t.Fatalf("wrong managed worktree binding: %q %q", path, branch)
		}
		return "running", "blocked"
	})
	if err != nil || len(facts.Worktrees) != 3 || facts.Reference != "refs/remotes/origin/HEAD" || facts.ReferenceOID != string(spec.Base) {
		t.Fatalf("bad inventory: %+v, %v", facts, err)
	}
	for _, f := range facts.Worktrees {
		switch f.Name {
		case filepath.Base(wt.Path):
			if !f.Managed || !f.Locked || f.StorageLock || f.GitStatus != "dirty" || f.Ancestry != "not_reachable" || f.ATOLedger != "blocked" {
				t.Fatalf("unsafe worktree evidence: %+v", f)
			}
		case "candidate":
			if !f.Detached || f.Locked || f.GitStatus != "clean" || f.Ancestry != "reachable" {
				t.Fatalf("clean worktree evidence: %+v", f)
			}
		case "repo":
			if !f.Main {
				t.Fatalf("main worktree not marked: %+v", f)
			}
		default:
			t.Fatalf("unexpected worktree: %+v", f)
		}
	}
	raw, err := json.Marshal(facts)
	if err != nil || strings.Contains(string(raw), filepath.Dir(spec.Repo.Root)) || strings.Contains(string(raw), "private-") {
		t.Fatalf("report leaked private metadata: %s, %v", raw, err)
	}
}

func TestObserveCheckoutChecksBranchAndBacklink(t *testing.T) {
	_, wt, _ := syntheticRepository(t, false)
	if got := ObserveCheckout(wt); got != "linked" {
		t.Fatalf("original checkout: %s", got)
	}
	other := wt
	other.Ref += "-different"
	if got := ObserveCheckout(other); got != "binding_changed" {
		t.Fatalf("wrong branch: %s", got)
	}
	other = wt
	other.Path = t.TempDir()
	raw, err := os.ReadFile(filepath.Join(wt.Path, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(other.Path, ".git")
	if err := os.WriteFile(marker, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if got := ObserveCheckout(other); got != "binding_changed" {
		t.Fatalf("copied marker: %s", got)
	}
	if err := os.WriteFile(marker, []byte("gitdir: ../elsewhere\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ObserveCheckout(other); got != "binding_changed" {
		t.Fatalf("unrelated pointer: %s", got)
	}
	if got := ObserveCheckout(wt); got != "linked" {
		t.Fatalf("original binding changed: %s", got)
	}
}
