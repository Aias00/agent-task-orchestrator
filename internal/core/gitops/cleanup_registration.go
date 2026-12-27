package gitops

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

func (s CleanupSnapshot) Registration(wt ports.Worktree) (ports.CleanupRegistration, error) {
	dir, err := openArchiveDir(s.gitdir)
	if err != nil {
		return ports.CleanupRegistration{}, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !os.SameFile(s.admin, info) {
		return ports.CleanupRegistration{}, cleanupRegistrationChanged()
	}
	return cleanupRegistration(wt, s.gitdir, dir)
}

func cleanupRegistration(wt ports.Worktree, original string, dir *os.File) (ports.CleanupRegistration, error) {
	var registration ports.CleanupRegistration
	back, err := archiveText(dir, "gitdir")
	if err != nil || linkedArchivePath(original, back) != filepath.Join(wt.Path, ".git") {
		return registration, cleanupRegistrationChanged()
	}
	common, err := archiveText(dir, "commondir")
	if err != nil || linkedArchivePath(original, common) != string(wt.Task.Repository.Key) {
		return registration, cleanupRegistrationChanged()
	}
	head, err := archiveText(dir, "HEAD")
	if err != nil || head != "ref: "+branchRef(taskID(wt.Task)) {
		return registration, cleanupRegistrationChanged()
	}
	admin, err := dirID(dir, false)
	if err != nil {
		return registration, err
	}
	// Bind the original backlink file as well as the directory. A newly
	// created registration can reuse an inode and contain identical Git text.
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), "gitdir", &st, unix.AT_SYMLINK_NOFOLLOW); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return registration, cleanupRegistrationChanged()
	}
	stamp := fmt.Sprintf("%d:%d:%d:%d:%s", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec, back)
	return ports.CleanupRegistration{Name: filepath.Base(original), Admin: admin,
		Backlink: ports.SHA256(fmt.Sprintf("%x", sha256.Sum256([]byte(stamp))))}, nil
}

// RecoverCleanupRemoval checks an absent checkout against its prepared
// receipt. If Git still lists the exact prunable registration, move just
// that admin directory into the existing archive vault. This leaves the
// checkout path and every other registration untouched.
func (r *Repository) RecoverCleanupRemoval(ctx context.Context, wt ports.Worktree, head ports.GitOID,
	registration *ports.CleanupRegistration, token ports.SHA256, checkUse func(context.Context, string) error, confirm bool) (string, error) {
	current, err := r.InspectCleanup(ctx, wt)
	if err != nil {
		return "", err
	}
	if current.Present || current.PrunableHead != "" && current.PrunableHead != head {
		return "", cleanupRegistrationChanged()
	}
	if registration == nil {
		if current.PrunableHead != "" {
			return "", cleanupRegistrationChanged()
		}
		return "", nil
	}
	name := registration.Name
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name ||
		registration.Admin.Inode == 0 || !digestPattern.MatchString(string(registration.Backlink)) || !digestPattern.MatchString(string(token)) {
		return "", failure(ports.ErrInvalidEvidence, "prepared Git registration binding is invalid")
	}
	common := string(wt.Task.Repository.Key)
	original := filepath.Join(common, "worktrees", name)
	loc := ports.ArchiveLocation{GitDir: original, Name: "cleanup-" + string(token), Admin: registration.Admin}
	parked := filepath.Join(common, worktreeArchiveVault, loc.Name)
	if current.PrunableHead == "" {
		if _, err := os.Lstat(original); !errors.Is(err, os.ErrNotExist) {
			return "", cleanupRegistrationChanged()
		}
		if _, err := os.Lstat(parked); errors.Is(err, os.ErrNotExist) {
			return "", nil // Git finished removing both paths.
		}
		if err := verifyCleanupRegistration(wt, original, parked, *registration); err != nil {
			return "", err
		}
		if confirm {
			// A prior rename may have reached disk without both directory
			// syncs or its ledger update completing.
			liveSync := syncCleanupPath(filepath.Dir(original))
			if errors.Is(liveSync, os.ErrNotExist) {
				liveSync = nil // Git may have pruned the now-empty container.
			}
			if err := errors.Join(syncCleanupParents(filepath.Dir(parked), common), liveSync); err != nil {
				return "", err
			}
		}
		return parked, nil
	}
	if _, err := os.Lstat(parked); !errors.Is(err, os.ErrNotExist) {
		return "", cleanupRegistrationChanged()
	}
	if err := verifyCleanupRegistration(wt, original, original, *registration); err != nil {
		return "", err
	}
	if checkUse != nil {
		if err := checkUse(ctx, original); err != nil {
			return "", err
		}
	}
	if confirm {
		// Recheck the checkout after probing for live users and before the move.
		current, err = r.InspectCleanup(ctx, wt)
		if err != nil || current.Present || current.PrunableHead != head {
			return "", cleanupRegistrationChanged()
		}
	}
	if err := directRef(ctx, wt.Task.Repository.Root, branchRef(taskID(wt.Task))); err != nil || !confirm {
		return "", err
	}
	admin, err := archiveRegistry(ctx, wt, loc, false)
	if err != nil {
		return "", err
	}
	defer admin.Close()
	actual, err := cleanupRegistration(wt, original, admin)
	if admin.Name() != original || err != nil || actual != *registration {
		return "", cleanupRegistrationChanged()
	}
	if err := parkArchiveRegistration(wt, loc, admin); err != nil {
		return "", err
	}
	return r.RecoverCleanupRemoval(ctx, wt, head, registration, token, nil, false)
}

func verifyCleanupRegistration(wt ports.Worktree, original, path string, expected ports.CleanupRegistration) error {
	dir, err := openArchiveDir(path)
	if err != nil {
		return cleanupRegistrationChanged()
	}
	defer dir.Close()
	registration, err := cleanupRegistration(wt, original, dir)
	if err != nil || registration != expected {
		return cleanupRegistrationChanged()
	}
	return nil
}

func cleanupRegistrationChanged() error {
	return failure(ports.ErrBindingChanged, "prepared Git worktree registration changed")
}
