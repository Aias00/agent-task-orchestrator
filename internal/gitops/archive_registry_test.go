package gitops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchiveUnregistersAndRestoresIndexAfterGitPrune(t *testing.T) {
	repo, wt, _ := syntheticRepository(t, false)
	ctx := t.Context()
	arch := WorktreeArchive{Repository: repo, Directory: filepath.Join(filepath.Dir(repo.WorktreesDir), "archives")}
	path := filepath.Join(wt.Path, "hello.txt")
	if err := os.WriteFile(path, []byte("only in index\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, wt.Path, nil, nil, "add", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("only in working tree\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loc, err := arch.Prepare(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if err = arch.Archive(ctx, wt, loc, false); err != nil {
		t.Fatal(err)
	}
	if err = arch.Archive(ctx, wt, loc, true); err != nil {
		t.Fatal(err)
	}
	root := wt.Task.Repository.Root
	s, err := gitText(ctx, root, nil, "worktree", "list", "--porcelain")
	if err != nil || strings.Contains(s, wt.Path) {
		t.Fatalf("retained active registration: %q (%v)", s, err)
	}
	if _, err = git(ctx, root, nil, nil, "gc", "--prune=now"); err != nil {
		t.Fatal(err)
	}
	if err = arch.Restore(ctx, wt, loc); err != nil {
		t.Fatal(err)
	}
	s, err = gitText(ctx, wt.Path, nil, "show", ":hello.txt")
	if err != nil || s != "only in index" {
		t.Fatalf("restored index %q, %v", s, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "only in working tree\n" {
		t.Fatalf("restored file %q, %v", data, err)
	}
}
