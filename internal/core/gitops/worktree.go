package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (r *Repository) policy(ctx context.Context, wt ports.Worktree) (ports.FrozenSpec, error) {
	if r.FrozenSpec == nil {
		return ports.FrozenSpec{}, failure(ports.ErrBindingChanged, "frozen worktree policy is unavailable")
	}
	spec, err := r.FrozenSpec(ctx, wt.Task)
	if err != nil {
		return spec, err
	}
	if spec.Base != wt.Base {
		return spec, failure(ports.ErrBindingChanged, "frozen worktree policy does not match")
	}
	for _, link := range spec.SharedEnvironmentLinks {
		if link != ".venv" && link != "venv" && link != "node_modules" {
			return spec, failure(ports.ErrInvalidSpec, "invalid shared environment link")
		}
	}
	return spec, nil
}

func branchRef(id ports.TaskID) string { return "refs/heads/" + ports.TaskBranch(id) }

// ExpectedWorktree locates a reserved checkout or its historical default path.
// It does not select the storage root for a new checkout.
func (r *Repository) ExpectedWorktree(task ports.TaskBinding, base ports.GitOID) (ports.Worktree, error) {
	wt, _, err := r.expectedWorktree(task, base)
	return wt, err
}

func (r *Repository) expectedWorktree(task ports.TaskBinding, base ports.GitOID) (ports.Worktree, WorktreeStorage, error) {
	id := taskID(task)
	wt := ports.Worktree{Task: task, Ref: ports.TaskBranch(id), Base: base}
	var storage WorktreeStorage
	if !taskPattern.MatchString(string(id)) || !filepath.IsAbs(r.WorktreesDir) ||
		!filepath.IsAbs(task.Repository.Root) || !filepath.IsAbs(string(task.Repository.Key)) {
		return wt, storage, failure(ports.ErrBindingChanged, "invalid task worktree binding")
	}
	wt.Path = filepath.Join(r.WorktreesDir, string(id))
	if r.LocalStorage != nil {
		p, _, err := r.LocalStorage.placement(task)
		if err != nil {
			return wt, storage, err
		}
		storage = p.Storage
		if storage.Root != "" {
			wt.Path = filepath.Join(storage.Root, "worktrees", string(id))
		}
	}
	return wt, storage, nil
}

func (r *Repository) binding(wt ports.Worktree) error {
	expected, storage, err := r.expectedWorktree(wt.Task, wt.Base)
	if err != nil {
		return err
	}
	if !oidPattern.MatchString(string(wt.Base)) || wt.Path != expected.Path || wt.Ref != expected.Ref {
		return failure(ports.ErrBindingChanged, "invalid task worktree binding")
	}
	if storage.Root != "" {
		return r.LocalStorage.available(storage, "worktrees")
	}
	return nil
}

func verifyRoot(ctx context.Context, root string, repoKey ports.RepoKey) error {
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real != root {
		return failure(ports.ErrBindingChanged, "worktree path changed")
	}
	top, err := gitText(ctx, root, nil, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil || top != root {
		return failure(ports.ErrBindingChanged, "Git top-level differs from the worktree")
	}
	common, err := gitText(ctx, root, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return failure(ports.ErrBindingChanged, "Git common directory unavailable")
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil || common != string(repoKey) {
		return failure(ports.ErrBindingChanged, "Git repository binding changed")
	}
	return nil
}

// VerifyRepository is an explicit operator diagnostic. Task admission
// and placement do not depend on this probe.
func (r *Repository) VerifyRepository(ctx context.Context, repo ports.Repository) error {
	if !filepath.IsAbs(repo.Root) || !filepath.IsAbs(string(repo.Key)) {
		return failure(ports.ErrBindingChanged, "invalid task worktree binding")
	}
	return verifyRoot(ctx, repo.Root, repo.Key)
}

func (r *Repository) Create(ctx context.Context, task ports.TaskBinding, spec ports.FrozenSpec) (ports.Worktree, error) {
	id := taskID(task)
	wt, _, err := r.expectedWorktree(task, spec.Base)
	if err != nil {
		return wt, err
	}
	if !oidPattern.MatchString(string(spec.Base)) {
		return wt, failure(ports.ErrBindingChanged, "invalid task worktree base")
	}
	for _, link := range spec.SharedEnvironmentLinks {
		if link != ".venv" && link != "venv" && link != "node_modules" {
			return wt, failure(ports.ErrInvalidSpec, "invalid shared environment link")
		}
	}
	root := task.Repository.Root
	var storage WorktreeStorage
	if r.LocalStorage != nil {
		storage, err = r.LocalStorage.reserve(task, filepath.Join(r.WorktreesDir, string(id)))
		if err != nil {
			return wt, err
		}
	}
	if storage.Root != "" {
		wt.Path = filepath.Join(storage.Root, "worktrees", string(id))
		// Keep the mount in use until Git finishes. Never create a missing custom directory here.
		dir, err := r.LocalStorage.openStorageDir(storage, "worktrees")
		if err != nil {
			return wt, err
		}
		defer dir.Close()
	} else if err := privateDir(r.WorktreesDir); err != nil {
		return wt, err
	}
	if _, err := os.Lstat(wt.Path); err == nil {
		return wt, failure(ports.ErrBusy, "task worktree already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return wt, err
	}
	env, err := checkoutEnv(ctx, root)
	if err != nil {
		return wt, err
	}
	base := string(spec.Base)
	ref, code, err := gitLimit(ctx, root, env, nil, 4096, "rev-parse", "--verify", "--quiet", branchRef(id))
	if err != nil && code != 1 {
		return wt, err
	}
	if code == 0 && strings.TrimSpace(string(ref)) != base {
		return wt, failure(ports.ErrBindingChanged, "existing task branch differs from the frozen base")
	}
	args := []string{"worktree", "add"}
	if storage.Root != "" {
		args = append(args, "--lock", "--reason", storageLockReason(storage))
	}
	if code == 1 {
		args = append(args, "-b", wt.Ref, wt.Path, base)
	} else {
		if err = directRef(ctx, root, branchRef(id)); err != nil {
			return wt, err
		}
		args = append(args, wt.Path, wt.Ref)
	}
	if _, err = git(ctx, root, env, nil, args...); err != nil {
		return wt, failure(ports.ErrLaunchFailed, "Git could not create the task worktree")
	}
	verified := false
	defer func() {
		if verified {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		head, err := r.branchHead(cleanup, wt)
		if err != nil || head != spec.Base {
			return
		}
		if err = r.Remove(cleanup, wt); err == nil && code == 1 {
			_, _ = git(cleanup, root, env, nil, "update-ref", "--no-deref", "-d", branchRef(id), base)
		}
	}()
	for _, link := range spec.SharedEnvironmentLinks {
		src, dst := filepath.Join(root, link), filepath.Join(wt.Path, link)
		target, err := filepath.EvalSymlinks(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return wt, err
		}
		if _, err = os.Lstat(dst); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return wt, err
		}
		if err = os.Symlink(target, dst); err != nil {
			return wt, err
		}
	}
	result, err := r.Verify(ctx, wt)
	verified = err == nil
	return result, err
}

func (r *Repository) Verify(ctx context.Context, wt ports.Worktree) (ports.Worktree, error) {
	current, _, err := readWorktree(ctx, wt)
	return current, err
}

// Read the metadata the worker needs directly from the selected checkout.
// An explicit gitfile prevents Git from walking up to a different repository.
func readWorktree(ctx context.Context, wt ports.Worktree) (ports.Worktree, string, error) {
	data, err := gitText(ctx, wt.Path, nil, "--git-dir="+filepath.Join(wt.Path, ".git"), "rev-parse", "--absolute-git-dir", "HEAD")
	dir, head, _ := strings.Cut(data, "\n")
	if err != nil || !filepath.IsAbs(dir) || !oidPattern.MatchString(head) {
		switch ObserveCheckout(wt) {
		case "missing":
			return wt, "", failure(ports.ErrBindingChanged, "Recorded worktree is missing. Inspect retained products and archives before recovery.")
		case "inaccessible":
			return wt, "", failure(ports.ErrBindingChanged, "Recorded worktree is inaccessible. Check storage access before recovery.")
		}
		return wt, "", failure(ports.ErrBindingChanged, "worktree HEAD is unavailable")
	}
	oid := ports.GitOID(head)
	wt.Head = &oid
	return wt, dir, nil
}

func (r *Repository) verifyLinkedWorktree(ctx context.Context, wt ports.Worktree) (ports.Worktree, string, error) {
	if err := r.binding(wt); err != nil {
		return wt, "", err
	}
	if err := verifyRoot(ctx, wt.Path, wt.Task.Repository.Key); err != nil {
		return wt, "", err
	}
	// Bind the exact linked checkout, not a repo with a spoofed common dir.
	gitdir, err := linkedGitDir(ctx, wt)
	if err != nil {
		return wt, "", err
	}
	marker := filepath.Join(wt.Path, ".git")
	if _, err = readRegular(marker, 64<<10); err != nil {
		return wt, "", err
	}
	back, err := readRegular(filepath.Join(gitdir, "gitdir"), 64<<10)
	pointer := strings.TrimSuffix(string(back), "\n")
	if pointer != "" && !filepath.IsAbs(pointer) {
		pointer = filepath.Join(gitdir, pointer)
	}
	if err != nil || pointer != marker {
		return wt, "", failure(ports.ErrBindingChanged, "linked Git metadata points elsewhere")
	}
	head, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", "HEAD")
	if err != nil || !oidPattern.MatchString(head) {
		return wt, "", failure(ports.ErrBindingChanged, "worktree HEAD is unavailable")
	}
	oid := ports.GitOID(head)
	wt.Head = &oid
	return wt, gitdir, nil
}

func linkedGitDir(ctx context.Context, wt ports.Worktree) (string, error) {
	gitdir, err := gitText(ctx, wt.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	gitdir, err = filepath.EvalSymlinks(gitdir)
	if err != nil || filepath.Dir(gitdir) != filepath.Join(string(wt.Task.Repository.Key), "worktrees") {
		return "", failure(ports.ErrBindingChanged, "linked Git metadata changed")
	}
	return gitdir, nil
}

func (r *Repository) Remove(ctx context.Context, wt ports.Worktree) error {
	return r.remove(ctx, wt, false)
}

func (r *Repository) remove(ctx context.Context, wt ports.Worktree, strict bool) error {
	if err := r.binding(wt); err != nil {
		return err
	}
	if _, err := os.Lstat(wt.Path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, _, err := r.verifyLinkedWorktree(ctx, wt); err != nil {
		return err
	}
	root := wt.Task.Repository.Root
	if err := verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
		return err
	}
	env, err := checkoutEnv(ctx, root)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if !strict {
		args = append(args, "--force")
	}
	if !strict && filepath.Dir(wt.Path) != r.WorktreesDir {
		gitdir, err := linkedGitDir(ctx, wt)
		if err != nil {
			return err
		}
		if r.storageOwnsLock(wt, gitdir) {
			args = append(args, "--force")
		}
	}
	if _, err = git(ctx, root, env, nil, append(args, wt.Path)...); err != nil {
		return failure(ports.ErrCleanupBlocked, "Git worktree removal failed")
	}
	return nil
}

func directRef(ctx context.Context, root, ref string) error {
	_, code, err := gitLimit(ctx, root, nil, nil, 4096, "symbolic-ref", "--quiet", "--no-recurse", ref)
	if code == 1 {
		return nil
	}
	if code == 0 {
		return failure(ports.ErrHostGitConflict, "task branch is symbolic")
	}
	return err
}

func (r *Repository) branchHead(ctx context.Context, wt ports.Worktree) (ports.GitOID, error) {
	head, _, err := r.verifiedBranchHead(ctx, wt)
	return head, err
}

func (r *Repository) verifiedBranchHead(ctx context.Context, wt ports.Worktree) (ports.GitOID, string, error) {
	_, gitdir, err := r.verifyLinkedWorktree(ctx, wt)
	if err != nil {
		return "", "", err
	}
	ref := branchRef(taskID(wt.Task))
	symbol, err := gitText(ctx, wt.Path, nil, "symbolic-ref", "--quiet", "--no-recurse", "HEAD")
	if err != nil || symbol != ref {
		return "", "", failure(ports.ErrBindingChanged, "worktree HEAD is attached to a different branch")
	}
	if err = directRef(ctx, wt.Path, ref); err != nil {
		return "", "", err
	}
	head, err := gitText(ctx, wt.Path, nil, "rev-parse", "--verify", ref)
	if err != nil || !oidPattern.MatchString(head) {
		return "", "", failure(ports.ErrHostGitConflict, "task branch head is unavailable")
	}
	return ports.GitOID(head), gitdir, nil
}

// VerifyUnstarted checks a previously created checkout before replaying a
// successor admission. Never treat an unrelated existing directory as ours.
func (r *Repository) VerifyUnstarted(ctx context.Context, wt ports.Worktree) (ports.Worktree, error) {
	wt, _, err := r.verifyLinkedWorktree(ctx, wt)
	if err != nil {
		return wt, err
	}
	branch, err := gitText(ctx, wt.Path, nil, "symbolic-ref", "HEAD")
	if err != nil || branch != branchRef(taskID(wt.Task)) || wt.Head == nil || *wt.Head != wt.Base {
		return wt, failure(ports.ErrBindingChanged, "unstarted worktree changed")
	}
	status, err := gitText(ctx, wt.Path, nil, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=none")
	if err != nil || status != "" {
		return wt, failure(ports.ErrBindingChanged, "unstarted worktree is not clean")
	}
	return wt, nil
}
