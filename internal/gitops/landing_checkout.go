package gitops

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

// A prepared verification of HEAD holds Git's locks on both HEAD and its
// referent. Re-read its symbolic name under those locks: two branches can
// have the same OID.
func withCheckoutHead(ctx context.Context, root string, env []string, update func(string, ports.GitOID) error) error {
	head, err := optionalOID(ctx, root, "HEAD")
	if err != nil {
		return err
	}
	cmd := gitCommand(ctx, root, env, "update-ref", "--stdin")
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	// EOF lets Git roll back its prepared locks even on timeout.
	cmd.Cancel = input.Close
	cmd.WaitDelay = time.Second
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		input.Close() // EOF aborts the prepared, read-only transaction.
		cmd.Wait()
	}()
	if _, err := fmt.Fprintf(input, "start\nverify HEAD %s\nprepare\n", head); err != nil {
		return err
	}
	lines := bufio.NewScanner(output)
	if !lines.Scan() || lines.Text() != "start: ok" || !lines.Scan() || lines.Text() != "prepare: ok" {
		return failure(ports.ErrHostGitConflict, "primary checkout changed before synchronization")
	}
	branch, err := checkoutBranch(ctx, root)
	if err != nil {
		return err
	}
	return update(branch, head)
}

type checkoutIndex struct {
	dir                 *os.File
	index, input, ready string
}

// Serialize the pending-marker check and ref CAS with checkout recovery.
// The directory lock is released by the kernel if its owner dies.
func withCheckoutLock(ctx context.Context, root string, env []string, t landingTarget, run func(checkoutIndex) error) error {
	index, err := gitText(ctx, root, env, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(index))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return failure(ports.ErrHostGitConflict, "primary checkout synchronization is busy")
	}
	input := index + ".ato-" + sha([]byte(t.syncRef))
	return run(checkoutIndex{dir: dir, index: index, input: input, ready: input + ".ready"})
}

// Git takes index.lock to stage paths or switch branches. A recognizable
// symlink lets the next host reclaim our lock under the directory flock.
func (f checkoutIndex) withIndexLock(run func() error) (err error) {
	lock := f.index + ".lock"
	name := filepath.Base(f.index) + ".ato-landing"
	owner, _ := os.Readlink(lock)
	if owner != name && owner != filepath.Base(f.input) {
		if err := os.Symlink(name, lock); err != nil {
			return failure(ports.ErrHostGitConflict, "primary checkout index is locked")
		}
	}
	defer func() { err = errors.Join(err, os.Remove(lock)) }()
	return run()
}

func syncLanding(ctx context.Context, root string, env []string, t landingTarget, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return withCheckoutLock(ctx, root, env, t, func(files checkoutIndex) error {
		var err error
		t.pending, err = optionalOID(ctx, root, t.syncRef)
		if err != nil || t.pending == "" {
			return err
		}
		if err := check(ctx); err != nil {
			return err
		}
		err = files.withIndexLock(func() error {
			return withCheckoutHead(ctx, root, env, func(branch string, head ports.GitOID) error {
				if branch != t.ref {
					return nil
				}
				return files.sync(ctx, root, env, &t, head, check)
			})
		})
		if err != nil {
			return err
		}
		for _, path := range []string{files.input, files.ready, files.input + ".resume", files.input + ".resume.lock"} {
			if err := removeSyncFile(path); err != nil {
				return err
			}
		}
		if err := check(ctx); err != nil {
			return err
		}
		_, err = git(ctx, root, env, nil, "update-ref", "--no-deref", "-d", t.syncRef, string(t.pending))
		return err
	})
}

func removeSyncFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (f checkoutIndex) sync(ctx context.Context, root string, env []string, t *landingTarget, head ports.GitOID, check func(context.Context) error) error {
	parent := t.syncBase
	if parent == "" {
		parentText, err := gitText(ctx, root, env, "rev-parse", string(t.witness)+"^")
		if err != nil {
			return err
		}
		parent = ports.GitOID(parentText)
	} else if yes, err := ancestor(ctx, root, parent, t.witness); err != nil || !yes {
		return failure(ports.ErrInvalidEvidence, "repair landing does not descend from the checkout sync base")
	}
	if t.pending != t.witness && t.pending != parent {
		return failure(ports.ErrInvalidEvidence, "checkout sync marker differs from the landing and its parent")
	}
	changes, err := landingDelta(ctx, root, env, parent, t.witness)
	if err != nil {
		return err
	}
	if head != t.witness {
		landed, err := ancestor(ctx, root, t.witness, head)
		if err != nil {
			return err
		}
		if !landed {
			return failure(ports.ErrHostGitConflict, "primary branch moved outside the landing before checkout sync")
		}
		return changedPathsClean(ctx, root, env, head, changes)
	}
	// The ready path and the index live on one filesystem. Empty means the
	// checkout write has not finished. Git publishes the complete index here
	// by rename. Installing it by rename consumes that evidence atomically.
	if t.pending == t.witness {
		st, err := os.Lstat(f.ready)
		if errors.Is(err, os.ErrNotExist) {
			return changedPathsClean(ctx, root, env, head, changes)
		}
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return failure(ports.ErrInvalidEvidence, "invalid checkout synchronization file")
		}
		if st.Size() > 0 {
			// A failed rename may have released the lock. Only install the
			// prepared index if its original is still the live index.
			src, srcErr := os.Stat(f.input)
			dst, dstErr := os.Stat(f.index)
			bothMissing := errors.Is(srcErr, os.ErrNotExist) && errors.Is(dstErr, os.ErrNotExist)
			if !bothMissing && (srcErr != nil || dstErr != nil || !os.SameFile(src, dst)) {
				// The user may already have synchronized the checkout.
				// Preserve their index, including any unrelated staging.
				return changedPathsClean(ctx, root, env, head, changes)
			}
			if err := os.Rename(f.ready, f.index); err != nil {
				return err
			}
			return changedPathsClean(ctx, root, env, head, changes)
		}
	}
	// An interrupted unpack can leave individual paths at either endpoint
	// while the live index still describes the parent. Only accept that
	// mixture once the durable marker says checkout writes have begun.
	if err := stagedPathsClean(ctx, root, env, parent, changes); err != nil {
		var conflict *ports.APIError
		if !errors.As(err, &conflict) || conflict.Code != ports.ErrHostGitConflict {
			return err
		}
		return changedPathsClean(ctx, root, env, head, changes)
	}
	dirty, err := worktreeChanges(ctx, root, env, parent)
	if err != nil {
		return err
	}
	start := parent
	if err := rejectOverlap(changes, dirty); err != nil {
		if t.pending == parent {
			return err
		}
		start, err = partialCheckoutTree(ctx, root, env, parent, head, changes, dirty)
		if err != nil {
			return err
		}
	}
	if t.pending == parent {
		if err := writeAtomic(f.ready, nil); err != nil {
			return err
		}
		if _, err := git(ctx, root, env, nil, "update-ref", "--no-deref", t.syncRef, string(head), string(parent)); err != nil {
			return err
		}
		t.pending = head
	}
	if err := check(ctx); err != nil {
		return err
	}
	// The separate input index preserves unrelated staging and index flags.
	// The child inherits the recovery flock in case its host dies first.
	for _, path := range []string{f.input, f.input + ".lock", f.input + ".resume.lock"} {
		if err := removeSyncFile(path); err != nil {
			return err
		}
	}
	if err := os.Link(f.index, f.input); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	input := f.input
	if start != parent {
		// Advance the private index over files already written. Keep the
		// hard link to the original index for the final installation check.
		input += ".resume"
		if _, err := git(ctx, root, append(env, "GIT_INDEX_FILE="+f.input), nil, "read-tree", "--index-output="+input, "-i", "-m", string(parent), string(start)); err != nil {
			return err
		}
	}
	cmd := gitCommand(ctx, root, append(env, "GIT_INDEX_FILE="+input), "read-tree", "--index-output="+f.ready, "-m", "-u", string(start), string(head))
	cmd.ExtraFiles = []*os.File{f.dir}
	if err := cmd.Run(); err != nil {
		return failure(ports.ErrHostGitConflict, "primary checkout could not be synchronized safely")
	}
	if err := check(ctx); err != nil {
		return err
	}
	return os.Rename(f.ready, f.index)
}

// Reconstruct the intermediate tree using only committed entries. Compare
// it against disk with a fresh index before allowing Git to touch any path.
func partialCheckoutTree(ctx context.Context, root string, env []string, parent, head ports.GitOID, changes []ports.DiffFile, dirty []string) (ports.GitOID, error) {
	treeEntries := func(tree ports.GitOID) (entries, error) {
		out, err := git(ctx, root, env, nil, "ls-tree", "-rz", string(tree))
		if err != nil {
			return nil, err
		}
		return readEntries(out, false)
	}
	mixed, err := treeEntries(parent)
	if err != nil {
		return "", err
	}
	target, err := treeEntries(head)
	if err != nil {
		return "", err
	}
	modified := make(map[string]bool, len(dirty))
	for _, name := range dirty {
		modified[name] = true
	}
	for _, change := range changes {
		if modified[change.Path] {
			if final, exists := target[change.Path]; exists {
				mixed[change.Path] = final
			} else {
				delete(mixed, change.Path)
			}
		}
	}
	tree, err := writeTree(ctx, root, env, mixed)
	if err != nil {
		return "", err
	}
	remaining, err := worktreeChanges(ctx, root, env, tree)
	if err != nil {
		return "", err
	}
	return tree, rejectOverlap(changes, remaining)
}
