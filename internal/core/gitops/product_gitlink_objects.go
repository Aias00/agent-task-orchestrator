package gitops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// Let Git resolve reftables, object types, and pack deltas without reading the
// submodule's config, alternates, or any path we have not opened with O_NOFOLLOW.
func gitlinkEvidence(ctx context.Context, admin, common, oidLength int) (gitlinkObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	head, err := gitlinkHEAD(admin, common)
	reftable := errors.Is(err, errGitlinkReftable)
	if err != nil && !reftable {
		return gitlinkObservation{}, err
	}
	invalid := failure(ports.ErrInvalidEvidence, "submodule HEAD could not be represented in the parent tree")
	if !reftable && !validGitlinkOID(head, oidLength) {
		return gitlinkObservation{}, invalid
	}

	root, err := os.MkdirTemp("", "ato-gitlink-")
	if err != nil {
		return gitlinkObservation{}, err
	}
	defer os.RemoveAll(root)
	format := "sha1"
	if oidLength == 64 {
		format = "sha256"
	}
	args := []string{"init", "--bare", "--template=", "--object-format=" + format}
	if reftable {
		args = append(args, "--ref-format=reftable")
	}
	if _, err := git(ctx, root, nil, nil, args...); err != nil {
		return gitlinkObservation{}, err
	}
	view := gitlinkObjectView{root: root}
	defer view.close()
	if reftable {
		head, err = view.reftableHEAD(ctx, admin, common)
		if err != nil {
			return gitlinkObservation{}, err
		}
		if !validGitlinkOID(head, oidLength) {
			return gitlinkObservation{}, invalid
		}
	}
	commit, err := view.commit(ctx, common, head)
	if err != nil {
		return gitlinkObservation{}, err
	}
	return gitlinkObservation{head: head, commit: commit}, nil
}

func validGitlinkOID(oid string, length int) bool {
	return len(oid) == length && oidPattern.MatchString(oid) && strings.Trim(oid, "0") != ""
}

func (v *gitlinkObjectView) commit(ctx context.Context, common int, head string) (string, error) {
	invalid := failure(ports.ErrInvalidEvidence, "submodule HEAD does not resolve to a commit in its object store")
	objects, err := unix.Openat(common, "objects", directoryOpenFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		return "", invalid
	}
	if err != nil {
		return "", err
	}
	defer unix.Close(objects)

	for oid, seen := head, map[string]bool{}; !seen[oid]; {
		seen[oid] = true
		if err := v.addLoose(objects, oid); errors.Is(err, unix.ENOENT) {
			if err := v.addPacks(ctx, objects, len(oid)); err != nil {
				return "", err
			}
		} else if err != nil {
			return "", err
		}
		commit, err := v.read(ctx, "rev-parse", "--verify", head+"^{commit}")
		if err == nil && validGitlinkOID(commit, len(head)) {
			return commit, nil
		}
		// A tag might refer to another object not yet in this view. Verify
		// the original HEAD again once that object is available.
		target, err := v.tagTarget(ctx, oid)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil || !validGitlinkOID(target, len(oid)) {
			return "", invalid
		}
		oid = target
	}
	return "", invalid
}

func (v *gitlinkObjectView) tagTarget(ctx context.Context, oid string) (string, error) {
	cmd := gitCommand(ctx, v.root, nil, "cat-file", "tag", oid)
	cmd.ExtraFiles = v.files
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	// Only the first header has the target. Drain the annotation without
	// retaining it and check Git's exit before trusting the header.
	const prefix = "object "
	header := make([]byte, len(prefix)+len(oid)+1)
	_, readErr := io.ReadFull(stdout, header)
	_, drainErr := io.Copy(io.Discard, stdout)
	if err := errors.Join(readErr, drainErr, cmd.Wait()); err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(string(header), prefix)
	if !ok || !strings.HasSuffix(target, "\n") {
		return "", failure(ports.ErrInvalidEvidence, "invalid submodule tag target header")
	}
	return strings.TrimSuffix(target, "\n"), nil
}

type gitlinkObjectView struct {
	root   string
	files  []*os.File
	packed bool
}

func (v *gitlinkObjectView) close() {
	for _, file := range v.files {
		file.Close()
	}
}

func (v *gitlinkObjectView) addLoose(objects int, oid string) error {
	dir, err := unix.Openat(objects, oid[:2], directoryOpenFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	return v.pin(dir, oid[2:], filepath.Join(v.root, "objects", oid[:2]))
}

func (v *gitlinkObjectView) pin(dir int, leaf, dstDir string) error {
	fd, err := unix.Openat(dir, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), leaf)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return failure(ports.ErrInvalidEvidence, "submodule Git storage contains a non-regular file")
	}
	if err := os.MkdirAll(dstDir, 0700); err != nil {
		file.Close()
		return err
	}
	// os/exec maps ExtraFiles to descriptors starting at 3 in the child.
	if err := os.Symlink(fmt.Sprintf("/dev/fd/%d", len(v.files)+3), filepath.Join(dstDir, leaf)); err != nil {
		file.Close()
		return err
	}
	v.files = append(v.files, file)
	return nil
}

func (v *gitlinkObjectView) addPacks(ctx context.Context, objects, oidLength int) error {
	if v.packed {
		return nil
	}
	v.packed = true
	fd, err := unix.Openat(objects, "pack", directoryOpenFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	pack := os.NewFile(uintptr(fd), "pack")
	defer pack.Close()
	dst := filepath.Join(v.root, "objects", "pack")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := pack.Readdirnames(64)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			stem, idx := strings.CutSuffix(name, ".idx")
			hash, named := strings.CutPrefix(stem, "pack-")
			if !idx || !named || len(hash) != oidLength || !oidPattern.MatchString(hash) {
				continue
			}
			if err := v.pin(fd, name, dst); err != nil {
				return err
			}
			if err := v.pin(fd, stem+".pack", dst); err != nil {
				return err
			}
		}
	}
}

func (v *gitlinkObjectView) reftableHEAD(ctx context.Context, admin, common int) (string, error) {
	gitdir := v.root
	if err := v.addReftable(common, gitdir); err != nil {
		return "", err
	}
	if admin != common {
		gitdir = filepath.Join(v.root, "worktrees", "submodule")
		if err := v.addReftable(admin, gitdir); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(gitdir, "HEAD"), []byte(reftableDummyHEAD+"\n"), 0600); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(gitdir, "commondir"), []byte("../..\n"), 0600); err != nil {
			return "", err
		}
	}
	return v.read(ctx, "--git-dir="+gitdir, "rev-parse", "--verify", "HEAD")
}

func (v *gitlinkObjectView) addReftable(source int, gitdir string) error {
	dir, err := unix.Openat(source, "reftable", directoryOpenFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	list, err := readGitlinkFile(dir, "tables.list", 64<<10)
	if err != nil {
		return err
	}
	dst := filepath.Join(gitdir, "reftable")
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	for line := range strings.Lines(string(list)) {
		name := strings.TrimSuffix(line, "\n")
		if !validPath(name) || strings.ContainsAny(name, "/\x00\r") ||
			!strings.HasSuffix(name, ".ref") && !strings.HasSuffix(name, ".log") {
			return failure(ports.ErrInvalidEvidence, "invalid submodule reftable name")
		}
		if err := v.pin(dir, name, dst); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dst, "tables.list"), list, 0600)
}

func (v *gitlinkObjectView) read(ctx context.Context, args ...string) (string, error) {
	cmd := gitCommand(ctx, v.root, nil, args...)
	cmd.ExtraFiles = v.files
	out := boundedBuffer{limit: 64 << 10}
	cmd.Stdout = &out
	err := cmd.Run()
	if out.exceeded {
		return "", errGitLimit
	}
	return strings.TrimSuffix(out.buf.String(), "\n"), err
}
