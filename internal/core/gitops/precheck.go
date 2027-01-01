package gitops

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// PrecheckCopy exports an immutable tree into a disposable independent Git
// repository. No linked worktree, shared object directory, hooks, config,
// ignored files or writable references back to the live repository.
func (r *Repository) PrecheckCopy(ctx context.Context, wt ports.Worktree, expected ports.ProductID, root string) (string, func(), error) {
	snapshot, err := r.AttemptSnapshot(ctx, wt)
	if err != nil {
		return "", nil, err
	}
	if snapshot.Product != expected || snapshot.Base != wt.Base || !oidPattern.MatchString(string(snapshot.Tree)) {
		return "", nil, failure(ports.ErrProductChanged, "precheck snapshot changed")
	}
	tree := string(snapshot.Tree)
	files, err := git(ctx, wt.Path, nil, nil, "ls-tree", "-r", "-z", tree)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range nul(files) {
		if !strings.HasPrefix(entry, "100644 blob ") && !strings.HasPrefix(entry, "100755 blob ") {
			return "", nil, failure(ports.ErrUnsupportedCapability, "precheck needs a regular file tree")
		}
	}
	pack, err := git(ctx, wt.Path, nil, []byte(tree+"\n"), "pack-objects", "--stdout", "--revs")
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(root, "precheck-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	fail := func(e error) (string, func(), error) { cleanup(); return "", nil, e }
	format := "sha1"
	if len(tree) == 64 {
		format = "sha256"
	}
	if _, err = git(ctx, dir, nil, nil, "init", "--template=", "--object-format="+format); err != nil {
		return fail(err)
	}
	if _, err = git(ctx, dir, nil, pack, "index-pack", "--stdin", "--strict"); err != nil {
		return fail(err)
	}
	if _, err = git(ctx, dir, nil, nil, "read-tree", "--reset", "-u", tree); err != nil {
		return fail(err)
	}
	if _, err = os.Stat(filepath.Join(dir, ".git", "index")); err != nil {
		return fail(err)
	}
	return dir, cleanup, nil
}
