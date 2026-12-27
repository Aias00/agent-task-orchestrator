package gitops

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
	return withPreparedHead(ctx, root, env, fmt.Sprintf("verify HEAD %s\n", head), func(*os.File) error {
		branch, err := checkoutBranch(ctx, root)
		if err != nil {
			return err
		}
		return update(branch, head)
	})
}

func withPreparedHead(ctx context.Context, root string, env []string, verify string, run func(*os.File) error) error {
	return withPreparedRefs(ctx, root, env, verify, nil, func(input *os.File, _ func() error) error {
		return run(input)
	})
}

func withPreparedRefs(ctx context.Context, root string, env []string, updates string, held []*os.File, run func(*os.File, func() error) error) (err error) {
	cmd := gitCommand(ctx, root, env, "update-ref", "--stdin")
	cmd.ExtraFiles = held
	source, input, err := os.Pipe()
	if err != nil {
		return err
	}
	defer source.Close()
	defer input.Close()
	cmd.Stdin = source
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
	source.Close()
	committed := false
	defer func() {
		input.Close() // EOF aborts a transaction that has not committed.
		if waitErr := cmd.Wait(); committed {
			err = errors.Join(err, waitErr)
		}
	}()
	if _, err := fmt.Fprintf(input, "start\n%sprepare\n", updates); err != nil {
		return err
	}
	lines := bufio.NewScanner(output)
	if !lines.Scan() || lines.Text() != "start: ok" || !lines.Scan() || lines.Text() != "prepare: ok" {
		return failure(ports.ErrHostGitConflict, "unable to prepare the Git reference transaction for landing")
	}
	return run(input, func() error {
		if _, err := input.WriteString("commit\n"); err != nil {
			return err
		}
		if !lines.Scan() || lines.Text() != "commit: ok" {
			return failure(ports.ErrHostGitConflict, "unable to commit the Git reference transaction for landing")
		}
		committed = true
		return nil
	})
}

type checkoutIndex struct {
	dir                            *os.File
	index, input, ready, lockOwner string
	target                         landingTarget
}

func landingCheckoutConflict(t landingTarget, category, message string, targetHead ports.GitOID) error {
	if targetHead == "" {
		targetHead = t.head
	}
	recovery := "preserve_host_worktree"
	if category == landingConflictTargetMoved {
		recovery = "reconcile_landing_receipt"
	}
	evidence := ports.LandingConflict{
		Category: category, Candidate: t.candidate, TargetRef: t.ref,
		TargetHead: targetHead, Recovery: recovery,
	}
	if t.witness != "" {
		evidence.Receipt = &ports.LandingReceipt{Target: t.ref, Head: t.witness}
	}
	return landingConflictFailure(message, evidence)
}

func landingIndexRecoveryConflict(owner string) error {
	candidate := strings.TrimPrefix(owner, candidateIndexLockPrefix)
	if candidate == owner || !oidPattern.MatchString(candidate) {
		candidate = ""
	}
	return landingConflictFailure("landing index recovery is busy", ports.LandingConflict{
		Category: landingConflictDirty, Candidate: ports.GitOID(candidate), Recovery: "preserve_host_worktree",
	})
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
	return withCheckoutIndex(dir, index, t, run)
}

func withCheckoutIndex(dir *os.File, index string, t landingTarget, run func(checkoutIndex) error) error {
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return landingCheckoutConflict(t, landingConflictDirty, "primary checkout synchronization is busy", "")
	}
	digest := sha([]byte(t.syncRef))
	input := index + ".ato-" + digest
	return run(checkoutIndex{dir: dir, index: index, input: input, ready: input + ".ready", lockOwner: t.indexLockOwner(), target: t})
}

const landingIndexLockPrefix = "index.ato-landing-"
const candidateIndexLockPrefix = landingIndexLockPrefix + "candidate-"

// Keep the owner in the lock itself so it is recoverable even before a
// landing witness exists and after the selected target changes.
func (t landingTarget) indexLockOwner() string {
	candidate := t.candidate
	if candidate == "" {
		suffix := strings.TrimPrefix(t.syncRef, "refs/worktree/ato-pending-sync/")
		oid, _, _ := strings.Cut(suffix, "/")
		candidate = ports.GitOID(oid)
	}
	return candidateIndexLockPrefix + string(candidate)
}

// Git takes index.lock to stage paths or switch branches. A recognizable
// symlink identifies this landing's lock during recovery.
func (f checkoutIndex) withIndexLock(run func() error) (err error) {
	dir := int(f.dir.Fd())
	lock := filepath.Base(f.index) + ".lock"
	buf := make([]byte, 256)
	n, _ := unix.Readlinkat(dir, lock, buf)
	var owner string
	if n > 0 {
		owner = string(buf[:n])
	}
	if owner != f.lockOwner {
		if owner == "index.ato-landing" || owner == filepath.Base(f.input) {
			if err := unix.Unlinkat(dir, lock, 0); err != nil {
				return err
			}
		}
		if err := unix.Symlinkat(f.lockOwner, dir, lock); err != nil {
			return landingCheckoutConflict(f.target, landingConflictDirty, "primary checkout index is locked", "")
		}
	}
	defer func() { err = errors.Join(err, unix.Unlinkat(dir, lock, 0)) }()
	return run()
}

// A host may die while holding index locks before or after the ref CAS.
// Consult the admin directories even if a linked checkout has since moved.
func recoverLandingIndexes(common string, owners ...string) error {
	dirs, err := landingIndexDirectories(common)
	if err != nil {
		return err
	}
	for _, path := range dirs {
		if err := recoverLandingIndex(path, owners); err != nil {
			return err
		}
	}
	return nil
}

func landingIndexDirectories(common string) ([]string, error) {
	registry := filepath.Join(common, "worktrees")
	dirs := []string{common}
	entries, err := os.ReadDir(registry)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(registry, entry.Name()))
		}
	}
	return dirs, nil
}

func landingIndexesNeedRecovery(common, owner string) (bool, error) {
	dirs, err := landingIndexDirectories(common)
	if err != nil {
		return false, err
	}
	for _, path := range dirs {
		target, err := os.Readlink(filepath.Join(path, "index.lock"))
		if target == owner {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.EINVAL) {
			return false, err
		}
	}
	return false, nil
}

func recoverLandingIndex(path string, owners []string) error {
	lock := filepath.Join(path, "index.lock")
	target, err := os.Readlink(lock)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.EINVAL) {
		return nil
	}
	if err != nil || !slices.Contains(owners, target) {
		return err
	}
	dir, err := openArchiveDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return landingIndexRecoveryConflict(target)
	}
	name := make([]byte, len(target)+1)
	n, err := unix.Readlinkat(fd, "index.lock", name)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.EINVAL) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(name[:n]) == target {
		return unix.Unlinkat(fd, "index.lock", 0)
	}
	return nil
}

// Hold each linked checkout's index and HEAD through the target ref CAS.
// Checkout uses the index before replacing HEAD, and commands such as
// symbolic-ref can update HEAD without taking the index lock.
func (r *Repository) withLandingWorktrees(ctx context.Context, root, common string, target landingTarget, run func([]*os.File, func() error) error) error {
	identity, err := readLandingRefIdentity(ctx, root, common, target.ref, false)
	if err != nil {
		return err
	}
	return withLandingRegistry(common, func(registry *os.File) error {
		paths, err := r.landingWorktrees(ctx, root, identity)
		if err != nil {
			return err
		}
		worktrees := make([]linkedLandingCheckout, 0, len(paths))
		registrations := make(map[string]struct{}, len(paths))
		for _, path := range paths {
			w, err := openLinkedLandingCheckout(path, registry)
			if err != nil {
				return err
			}
			defer w.close()
			id := filepath.Base(w.admin.Name())
			if _, duplicate := registrations[id]; duplicate {
				return registryConflict()
			}
			registrations[id] = struct{}{}
			worktrees = append(worktrees, w)
		}
		if err := checkLandingRegistry(registry, registrations); err != nil {
			return err
		}
		verify := func() error {
			if !sameLandingDirectory(registry, registry.Name()) {
				return registryConflict()
			}
			if err := unix.Faccessat(int(registry.Fd()), ".", unix.W_OK, unix.AT_EACCESS); !errors.Is(err, unix.EACCES) {
				return registryConflict()
			}
			if err := checkLandingRegistry(registry, registrations); err != nil {
				return err
			}
			current, err := r.landingWorktrees(ctx, root, identity)
			if err != nil {
				return err
			}
			if !slices.Equal(paths, current) {
				return registryConflict()
			}
			for _, w := range worktrees {
				if err := w.verify(registry); err != nil {
					return err
				}
			}
			return nil
		}
		var lockNext func(int, []*os.File) error
		lockNext = func(i int, held []*os.File) error {
			if i == len(worktrees) {
				// The CAS child keeps the registry flock if the host dies.
				return run(append(held, registry), verify)
			}
			w := worktrees[i]
			return w.withLocks(ctx, root, registry, target, func(input *os.File) error {
				// The CAS child retains the flock and prepared HEAD
				// transaction if the host dies while the CAS is running.
				return lockNext(i+1, append(held, w.admin, input))
			})
		}
		return lockNext(0, nil)
	})
}

func (w linkedLandingCheckout) withLocks(ctx context.Context, root string, registry *os.File, target landingTarget, run func(*os.File) error) error {
	if !sameLandingDirectory(w.admin, w.admin.Name()) {
		return registryConflict()
	}
	if err := w.verify(registry); err != nil {
		return err
	}
	index := filepath.Join(w.admin.Name(), "index")
	return withCheckoutIndex(w.admin, index, target, func(files checkoutIndex) error {
		return files.withIndexLock(func() error {
			// Keep Git in the original repository even if the worktree
			// moves or its old path is reused after validation.
			env := append(slices.Clone(gitEnvironment), "GIT_DIR="+w.admin.Name(), "GIT_COMMON_DIR="+filepath.Dir(registry.Name()))
			head, err := optionalOIDWithEnv(ctx, root, env, "HEAD")
			if err != nil {
				return err
			}
			// Dereferencing HEAD could lock the shared target branch.
			verify := fmt.Sprintf("option no-deref\nverify HEAD %s\n", head)
			return withPreparedHead(ctx, root, env, verify, run)
		})
	})
}

func (r *Repository) syncLanding(ctx context.Context, root string, env []string, t landingTarget, check func(context.Context) error) error {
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
				common, err := gitText(ctx, root, env, "rev-parse", "--path-format=absolute", "--git-common-dir")
				if err != nil {
					return err
				}
				identity, err := readLandingRefIdentity(ctx, root, common, t.ref, false)
				if err != nil {
					return err
				}
				if _, err := r.landingWorktrees(ctx, root, identity); err != nil {
					return err
				}
				if branch != t.ref {
					if t.pending != t.witness {
						return nil
					}
					// A previous unpack may have touched files. A branch
					// switch can only clear that marker once those paths
					// agree with the current checkout's index and HEAD.
					changes, _, err := t.syncChanges(ctx, root, env)
					if err != nil {
						return err
					}
					if head == "" {
						return landingCheckoutConflict(t, landingConflictTargetMoved, "checkout changed during landing synchronization", head)
					}
					return changedPathsClean(ctx, root, env, head, changes)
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

func (t landingTarget) syncChanges(ctx context.Context, root string, env []string) ([]ports.DiffFile, ports.GitOID, error) {
	parent := t.syncBase
	if parent == "" {
		parentText, err := gitText(ctx, root, env, "rev-parse", string(t.witness)+"^")
		if err != nil {
			return nil, "", err
		}
		parent = ports.GitOID(parentText)
	} else if yes, err := ancestor(ctx, root, parent, t.witness); err != nil || !yes {
		return nil, "", failure(ports.ErrInvalidEvidence, "repair landing does not descend from the checkout sync base")
	}
	if t.pending != t.witness && t.pending != parent {
		return nil, "", failure(ports.ErrInvalidEvidence, "checkout sync marker differs from the landing and its parent")
	}
	changes, err := landingDelta(ctx, root, env, parent, t.witness)
	return changes, parent, err
}

func (f checkoutIndex) sync(ctx context.Context, root string, env []string, t *landingTarget, head ports.GitOID, check func(context.Context) error) error {
	changes, parent, err := t.syncChanges(ctx, root, env)
	if err != nil {
		return err
	}
	if head != t.witness {
		landed, err := ancestor(ctx, root, t.witness, head)
		if err != nil {
			return err
		}
		if !landed {
			return landingCheckoutConflict(*t, landingConflictTargetMoved, "primary branch moved outside the landing before checkout sync", head)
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
		return landingCheckoutConflict(*t, landingConflictDirty, "primary checkout could not be synchronized safely", head)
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
