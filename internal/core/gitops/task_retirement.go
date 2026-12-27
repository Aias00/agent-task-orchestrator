package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// CheckRetirement verifies that the checkout has no local-only data and
// that each bound commit is reachable from the repository's local main.
func CheckRetirement(ctx context.Context, wt ports.Worktree, s CleanupSnapshot, commits []ports.GitOID) (ports.GitOID, error) {
	if !s.Present {
		return "", failure(ports.ErrCleanupBlocked, "checkout_missing_without_receipt")
	}
	if s.locked {
		return "", failure(ports.ErrCleanupBlocked, "checkout_locked")
	}
	if len(s.Changes) != 0 {
		return "", failure(ports.ErrCleanupBlocked, "checkout_has_local_changes")
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if _, err := os.Lstat(s.gitdir + "/" + name); !os.IsNotExist(err) {
			return "", failure(ports.ErrCleanupBlocked, "checkout_has_git_operation")
		}
	}
	flags, _, err := ReadOnlyGit(ctx, wt.Path, true, 16<<20, "ls-files", "-v", "-z")
	if err != nil {
		return "", failure(ports.ErrCleanupBlocked, "checkout_index_unverified")
	}
	for _, entry := range nul(flags) {
		if len(entry) == 0 || entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z' {
			return "", failure(ports.ErrCleanupBlocked, "checkout_index_unverified")
		}
	}

	return CheckRetirementCommits(ctx, wt, s.Head, commits)
}

// CheckRetirementCommits also works during receipt recovery after removal.
func CheckRetirementCommits(ctx context.Context, wt ports.Worktree, head ports.GitOID, commits []ports.GitOID) (ports.GitOID, error) {
	root := wt.Task.Repository.Root
	if err := verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
		return "", failure(ports.ErrCleanupBlocked, "integration_ref_unverified")
	}
	if _, err := os.Lstat(filepath.Join(string(wt.Task.Repository.Key), "info", "grafts")); !os.IsNotExist(err) {
		return "", failure(ports.ErrCleanupBlocked, "integration_ref_unverified")
	}
	target := "refs/heads/main"
	if wt.Ref == target {
		return "", failure(ports.ErrCleanupBlocked, "integration_ref_unverified")
	}
	if _, code, err := ReadOnlyGit(ctx, root, false, 4096, "symbolic-ref", "--quiet", "--no-recurse", target); err == nil || code != 1 {
		return "", failure(ports.ErrCleanupBlocked, "integration_ref_unverified")
	}
	main, err := gitText(ctx, root, nil, "rev-parse", "--verify", target)
	if err != nil || !oidPattern.MatchString(main) {
		return "", failure(ports.ErrCleanupBlocked, "integration_ref_unverified")
	}
	for _, oid := range append([]ports.GitOID{head}, commits...) {
		if !oidPattern.MatchString(string(oid)) {
			return "", failure(ports.ErrCleanupBlocked, "product_commit_unverified")
		}
		if _, code, err := ReadOnlyGit(ctx, root, false, 4096, "merge-base", "--is-ancestor", string(oid), main); err != nil {
			if code == 1 {
				return "", failure(ports.ErrCleanupBlocked, "checkout_has_unmerged_commits")
			}
			return "", failure(ports.ErrCleanupBlocked, "product_commit_unverified")
		}
	}
	return ports.GitOID(main), nil
}

// RetirementIdentity binds the root and Git marker as well as the existing
// registration witness. A replacement at the same path invalidates review.
func (s CleanupSnapshot) RetirementIdentity(wt ports.Worktree) (string, error) {
	var root, marker unix.Stat_t
	if err := unix.Lstat(wt.Path, &root); err != nil {
		return "", err
	}
	if err := unix.Lstat(wt.Path+"/.git", &marker); err != nil {
		return "", err
	}
	if s.root == nil || s.marker == nil {
		return "", cleanupRegistrationChanged()
	}
	for path, old := range map[string]os.FileInfo{wt.Path: s.root, wt.Path + "/.git": s.marker} {
		if now, err := os.Lstat(path); err != nil || !os.SameFile(old, now) {
			return "", cleanupRegistrationChanged()
		}
	}
	return strings.Join([]string{
		fmt.Sprintf("%d:%d:%d:%d", root.Dev, root.Ino, root.Ctim.Sec, root.Ctim.Nsec),
		fmt.Sprintf("%d:%d:%d:%d", marker.Dev, marker.Ino, marker.Ctim.Sec, marker.Ctim.Nsec),
	}, "/"), nil
}

func (r *Repository) RemoveRetiredCheckout(ctx context.Context, wt ports.Worktree, s CleanupSnapshot, registration ports.CleanupRegistration) error {
	return r.removeArchivedCheckout(ctx, wt, s, &registration, true)
}
