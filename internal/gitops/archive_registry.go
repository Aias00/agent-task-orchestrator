package gitops

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

// Keep the original admin directory (index, shared indexes, per-worktree refs,
// config and reflogs) on the same filesystem as the Git repository, outside
// Git's worktrees directory. Its gitdir backlink remains valid on restore.
func archiveRegistry(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, restore bool) (*os.File, error) {
	root := string(wt.Task.Repository.Key)
	common, err := openArchiveDir(root)
	if err != nil {
		return nil, err
	}
	defer common.Close()
	// Git GC prunes an empty worktrees/ directory after the last checkout
	// has been archived. Recreate only the container, never the registration.
	if err = unix.Mkdirat(int(common.Fd()), "worktrees", 0755); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, err
	}
	registrations, err := openArchiveDir(filepath.Join(root, "worktrees"))
	if err != nil {
		return nil, archiveBindingError()
	}
	defer registrations.Close()
	const vaultName = "ato-worktree-archives"
	if err = unix.Mkdirat(int(common.Fd()), vaultName, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, err
	}
	if err = common.Sync(); err != nil {
		return nil, err
	}
	vault, err := openArchiveDir(filepath.Join(root, vaultName))
	if err != nil {
		return nil, archiveBindingError()
	}
	defer vault.Close()
	if _, err = dirID(vault, true); err != nil {
		return nil, err
	}
	name := filepath.Base(loc.GitDir)
	live, err := entryID(registrations, name)
	if err != nil {
		return nil, err
	}
	parked, err := entryID(vault, loc.Name)
	if err != nil {
		return nil, err
	}
	empty := ports.FileIdentity{}
	switch {
	case live == loc.Admin && parked == empty:
		return openArchiveDir(loc.GitDir)
	case live == empty && parked == loc.Admin:
		if !restore {
			return openArchiveDir(filepath.Join(vault.Name(), loc.Name))
		}
	default:
		return nil, archiveBindingError()
	}
	// A user may have checked the branch out again under another path.
	rows, err := git(ctx, wt.Task.Repository.Root, nil, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	for _, line := range nul(rows) {
		if line == "branch "+branchRef(taskID(wt.Task)) || line == "worktree "+wt.Path {
			return nil, archiveBindingError()
		}
	}
	if err = renameArchive(int(vault.Fd()), loc.Name, int(registrations.Fd()), name); err != nil {
		return nil, archiveBindingError()
	}
	if err = vault.Sync(); err != nil {
		return nil, err
	}
	if err = registrations.Sync(); err != nil {
		return nil, err
	}
	return openArchiveDir(loc.GitDir)
}

func parkArchiveRegistration(wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File) error {
	vaultPath := filepath.Join(string(wt.Task.Repository.Key), "ato-worktree-archives")
	if admin.Name() == filepath.Join(vaultPath, loc.Name) {
		return nil
	}
	live, err := openArchiveDir(filepath.Dir(loc.GitDir))
	if err != nil {
		return err
	}
	defer live.Close()
	dst, err := openArchiveDir(vaultPath)
	if err != nil {
		return err
	}
	defer dst.Close()
	if _, err = dirID(dst, true); err != nil {
		return err
	}
	name := filepath.Base(loc.GitDir)
	id, err := entryID(live, name)
	if err != nil || id != loc.Admin {
		return archiveBindingError()
	}
	if err = renameArchive(int(live.Fd()), name, int(dst.Fd()), loc.Name); err != nil {
		return archiveIOError()
	}
	if err = dst.Sync(); err != nil {
		return err
	}
	return live.Sync()
}

// Objects reachable only from a staged index cease to be Git GC roots once
// its registration moves. Keep private copies of just the staged blobs not
// already retained by the pinned HEAD tree.
func archiveStaged(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File, restore bool) error {
	root := wt.Task.Repository.Root
	indexEnv := append(append([]string{}, gitEnvironment...), "GIT_INDEX_FILE="+filepath.Join(admin.Name(), "index"))
	raw, err := git(ctx, root, indexEnv, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	index, err := readEntries(raw, true)
	if err != nil {
		return err
	}
	raw, err = git(ctx, root, nil, nil, "ls-tree", "-rz", string(loc.Head))
	if err != nil {
		return err
	}
	tree, err := readEntries(raw, false)
	if err != nil {
		return err
	}
	reachable := make(map[string]bool, len(tree))
	for _, e := range tree {
		reachable[e.oid] = true
	}
	needed := map[string]bool{}
	for _, e := range index {
		if e.mode != "160000" && !reachable[e.oid] {
			needed[e.oid] = true
		}
	}
	if len(needed) == 0 {
		return nil
	}
	const name = "ato-staged-blobs"
	if !restore {
		if err = unix.Mkdirat(int(admin.Fd()), name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
	}
	blobs, err := openArchiveDir(filepath.Join(admin.Name(), name))
	if err != nil {
		return archiveBindingError()
	}
	defer blobs.Close()
	if _, err = dirID(blobs, true); err != nil {
		return err
	}
	for _, oid := range sortedKeys(needed) {
		if err = archiveBlob(ctx, root, blobs, oid, restore); err != nil {
			return err
		}
	}
	if err = blobs.Sync(); err != nil {
		return err
	}
	return admin.Sync()
}

func archiveBlob(ctx context.Context, root string, blobs *os.File, oid string, restore bool) error {
	f, err := archiveFile(blobs, oid)
	if errors.Is(err, unix.ENOENT) && !restore {
		tmp, err := os.CreateTemp(blobs.Name(), ".blob-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		cmd := exec.CommandContext(ctx, "/usr/bin/git", "-C", root, "cat-file", "blob", oid)
		cmd.Env = gitEnvironment
		cmd.Stdout = tmp
		err = cmd.Run()
		if err == nil {
			err = tmp.Sync()
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if err = renameArchive(int(blobs.Fd()), filepath.Base(tmp.Name()), int(blobs.Fd()), oid); err != nil {
			return err
		}
		f, err = archiveFile(blobs, oid)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	defer f.Close()
	hash := func(write bool) error {
		args := []string{"-C", root, "hash-object", "--stdin"}
		if write {
			args = append(args, "-w")
		}
		cmd := exec.CommandContext(ctx, "/usr/bin/git", args...)
		cmd.Env = gitEnvironment
		cmd.Stdin = f
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != oid {
			return archiveBindingError()
		}
		return nil
	}
	if err = hash(false); err != nil {
		return err
	}
	if !restore {
		return nil
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return hash(true)
}
