package gitops

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

type entry struct{ mode, oid string }
type entries map[string]entry

func readEntries(raw []byte, index bool) (entries, error) {
	out := make(entries)
	for _, line := range nul(raw) {
		header, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(header)
		if !ok || !validPath(name) || len(fields) != 3 {
			return nil, failure(ports.ErrHostGitFailed, "invalid Git tree or index entry")
		}
		oid := fields[2]
		if index {
			if fields[2] != "0" {
				return nil, failure(ports.ErrCleanupBlocked, "resolve index conflicts before retaining a product")
			}
			oid = fields[1]
		}
		mode := fields[0]
		if (mode != "100644" && mode != "100755" && mode != "120000" && mode != "160000") || !oidPattern.MatchString(oid) {
			return nil, failure(ports.ErrHostGitFailed, "invalid Git mode or object ID")
		}
		out[name] = entry{mode, oid}
	}
	return out, nil
}

func excluded(name string, links []string, descendants bool) bool {
	if name == ".codex/tasks" || strings.HasPrefix(name, ".codex/tasks/") {
		return true
	}
	for _, link := range links {
		if name == link || descendants && strings.HasPrefix(name, link+"/") {
			return true
		}
	}
	return false
}

const directoryOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func parentFD(rootFD int, path string) (int, string, error) {
	path = strings.TrimSuffix(path, "/")
	if !validPath(path) {
		return -1, "", failure(ports.ErrInvalidEvidence, "invalid Git path")
	}
	parent, leaf := filepath.Split(path)
	fd, err := openDirectoryAt(rootFD, strings.TrimSuffix(parent, "/"))
	return fd, leaf, err
}

type visibleEntry struct {
	stat unix.Stat_t
	kind uint32
	data []byte
}

func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

func readVisible(rootFD int, name string, max int64) (*visibleEntry, error) {
	fd, leaf, err := parentFD(rootFD, name)
	if gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err = unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); gone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := &visibleEntry{stat: st, kind: uint32(st.Mode) & unix.S_IFMT}
	switch result.kind {
	case unix.S_IFLNK:
		for size := 256; size <= 1<<20; size *= 2 {
			buf := make([]byte, size)
			n, err := unix.Readlinkat(fd, leaf, buf)
			if err != nil {
				return nil, err
			}
			if n < size {
				result.data = buf[:n]
				break
			}
		}
		if result.data == nil {
			return nil, failure(ports.ErrInvalidEvidence, "symlink target exceeds collection limit")
		}
	case unix.S_IFREG:
		fileFD, err := unix.Openat(fd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		f := os.NewFile(uintptr(fileFD), leaf)
		defer f.Close()
		if err = unix.Fstat(fileFD, &st); err != nil {
			return nil, err
		}
		if !sameMetadata(result.stat, st) {
			return nil, failure(ports.ErrProductChanged, "file changed before reading product")
		}
		var source io.Reader = f
		if max >= 0 {
			source = io.LimitReader(f, max)
		}
		if result.data, err = io.ReadAll(source); err != nil {
			return nil, err
		}
		if err = unix.Fstat(fileFD, &st); err != nil {
			return nil, err
		}
		if !sameMetadata(result.stat, st) {
			return nil, failure(ports.ErrProductChanged, "file changed while reading product")
		}
	}
	if err = unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if !sameMetadata(result.stat, st) {
		return nil, failure(ports.ErrProductChanged, "entry changed while reading product")
	}
	return result, nil
}

func sameMetadata(before, after unix.Stat_t) bool {
	return before.Dev == after.Dev && before.Ino == after.Ino && before.Mode == after.Mode && before.Nlink == after.Nlink && before.Size == after.Size && before.Mtim == after.Mtim && before.Ctim == after.Ctim
}

func (v *visibleEntry) mode() string {
	if v.kind == unix.S_IFLNK {
		return "120000"
	}
	if v.stat.Mode&0100 != 0 {
		return "100755"
	}
	return "100644"
}

func worktreeFD(root string) (int, error) {
	return unix.Open(root, directoryOpenFlags, 0)
}

func headEnv(ctx context.Context, wt ports.Worktree) (string, []string, error) {
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return "", nil, err
	}
	head, err := gitText(ctx, wt.Path, env, "rev-parse", "--verify", "HEAD")
	return head, env, err
}

type visibleFileVisitor func(rootFD int, name string, file *visibleEntry) error

func walkVisibleFiles(ctx context.Context, root string, names []string, limit int64, secureRoot bool, visit visibleFileVisitor) error {
	open := worktreeFD
	if secureRoot {
		open = openAbsoluteDirectory
	}
	fd, err := open(root)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		file, err := readVisible(fd, name, limit)
		if err != nil {
			return err
		}
		if err := visit(fd, name, file); err != nil {
			return err
		}
	}
	return nil
}

func fingerprintWithLimit(ctx context.Context, wt ports.Worktree, links []string, limit int64, attemptGitDir string) (string, error) {
	root := wt.Path
	fileLimit := limit
	if limit >= 0 {
		fileLimit++
	}
	env, err := checkoutEnv(ctx, root)
	if err != nil {
		return "", err
	}
	head, err := gitText(ctx, root, env, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", err
	}
	staged, err := git(ctx, root, env, nil, "ls-files", "--stage", "-v", "-z")
	if err != nil {
		return "", err
	}
	other, err := git(ctx, root, env, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	gitlinks := map[string]string{}
	for _, line := range nul(staged) {
		meta, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			return "", failure(ports.ErrInvalidEvidence, "invalid tripwire index entry")
		}
		if fields[1] == "160000" {
			gitlinks[name] = fields[2]
		} else if _, ok := gitlinks[name]; !ok {
			gitlinks[name] = ""
		}
	}
	for _, name := range nul(other) {
		if _, ok := gitlinks[name]; !ok {
			gitlinks[name] = ""
		}
	}
	names := sortedKeys(gitlinks)
	selected := names[:0]
	for _, name := range names {
		if excluded(name, links, false) {
			continue
		}
		if err := checkUTF8(name); err != nil {
			return "", err
		}
		selected = append(selected, name)
	}
	rows := make([][]any, 0, len(selected))
	err = walkVisibleFiles(ctx, root, selected, fileLimit, true, func(fd int, name string, file *visibleEntry) error {
		if file != nil && limit >= 0 && int64(len(file.data)) > limit {
			return failure(ports.ErrArtifactTooLarge, "attempt product file exceeds the collection limit")
		}
		switch {
		case file == nil:
			rows = append(rows, []any{name, "missing"})
		case file.kind == unix.S_IFLNK:
			if err := checkUTF8(string(file.data)); err != nil {
				return err
			}
			rows = append(rows, []any{name, "link", string(file.data)})
		case file.kind == unix.S_IFREG:
			rows = append(rows, []any{name, "file", uint32(file.stat.Mode) & 07777, sha(file.data)})
		case file.kind == unix.S_IFDIR && gitlinks[name] != "":
			var submodule any
			gitlink, err := observedGitlink(ctx, fd, wt, attemptGitDir, name, file.stat, gitlinks[name])
			if err != nil {
				return err
			}
			if gitlink.head != "" {
				submodule = gitlink.head
			}
			rows = append(rows, []any{name, "gitlink", submodule})
		default:
			rows = append(rows, []any{name, "other", file.kind})
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	payload, err := canonical(map[string]any{"head": head, "index": sha(staged), "entries": rows})
	if err != nil {
		return "", err
	}
	return sha(payload), nil
}

func rawOID(format string, data []byte) (string, error) {
	var digest hash.Hash
	switch format {
	case "sha1":
		digest = sha1.New()
	case "sha256":
		digest = sha256.New()
	default:
		return "", failure(ports.ErrHostGitFailed, "unsupported Git object format")
	}
	fmt.Fprintf(digest, "blob %d\x00", len(data))
	digest.Write(data)
	return hex.EncodeToString(digest.Sum(nil)), nil
}

type rawProduct struct {
	baseline, entries entries
	id                ports.ProductID
	env               []string
}

func rawSnapshot(ctx context.Context, wt ports.Worktree, links []string, write bool, expected entries) (rawProduct, error) {
	return collectRawSnapshot(ctx, wt, links, write, expected, "", wt.Base)
}

// A verified attemptGitDir enables the bounded attempt snapshot and identifies
// the worktree's private modules directory.
func collectRawSnapshot(ctx context.Context, wt ports.Worktree, links []string, write bool, expected entries, attemptGitDir string, baseline ports.GitOID) (rawProduct, error) {
	var p rawProduct
	var changedBytes int
	var fileLimit int64 = -1
	bounded := attemptGitDir != ""
	if bounded {
		fileLimit = attemptFileBytes + 1
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return p, err
	}
	p.env = env
	raw, err := git(ctx, wt.Path, env, nil, "ls-tree", "-rz", "--full-tree", string(baseline))
	if err != nil {
		return p, err
	}
	p.baseline, err = readEntries(raw, false)
	if err != nil {
		return p, err
	}
	raw, err = git(ctx, wt.Path, env, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return p, err
	}
	staged, err := readEntries(raw, true)
	if err != nil {
		return p, err
	}
	raw, err = git(ctx, wt.Path, env, nil, "ls-files", "--cached", "--ignored", "--exclude-standard", "-z")
	if err != nil {
		return p, err
	}
	ignored := map[string]bool{}
	for _, name := range nul(raw) {
		ignored[name] = true
	}
	raw, err = git(ctx, wt.Path, env, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return p, err
	}
	names := map[string]bool{}
	for name := range p.baseline {
		names[name] = true
	}
	for name := range staged {
		if !ignored[name] {
			names[name] = true
		}
	}
	for _, name := range nul(raw) {
		if !strings.HasSuffix(name, "/") {
			names[name] = true
		}
	}
	format, err := gitText(ctx, wt.Path, env, "rev-parse", "--show-object-format")
	if err != nil {
		return p, err
	}
	rows := make([][3]string, 0, len(names))
	p.entries = make(entries, len(names))
	paths := sortedKeys(names)
	visible := paths[:0]
	for _, name := range paths {
		if excluded(name, links, true) {
			if original, had := p.baseline[name]; had {
				p.entries[name] = original
			}
			continue
		}
		visible = append(visible, name)
	}
	err = walkVisibleFiles(ctx, wt.Path, visible, fileLimit, bounded, func(fd int, name string, file *visibleEntry) error {
		original := p.baseline[name]
		stagedEntry := staged[name]
		if file == nil || file.kind == unix.S_IFDIR {
			if stagedEntry.mode != "160000" {
				return nil
			}
			rows = append(rows, [3]string{hex.EncodeToString([]byte(name)), stagedEntry.mode, stagedEntry.oid})
			gitlink := stagedEntry
			if bounded {
				// The publication fingerprint uses the index entry above.
				// Attempt trees omit gitlinks whose checkout is absent.
				if file == nil {
					return nil
				}
				observed, err := observedGitlink(ctx, fd, wt, attemptGitDir, name, file.stat, stagedEntry.oid)
				if err != nil {
					return err
				}
				if observed.commit == "" {
					return nil
				}
				gitlink.oid = observed.commit
			}
			p.entries[name] = gitlink
			return nil
		}
		if file.kind != unix.S_IFREG && file.kind != unix.S_IFLNK {
			return failure(ports.ErrHostGitFailed, "unsupported file type in product")
		}
		if bounded && len(file.data) > attemptFileBytes {
			return failure(ports.ErrArtifactTooLarge, "attempt snapshot file exceeds the collection limit")
		}
		oid, err := rawOID(format, file.data)
		if err != nil {
			return err
		}
		current := entry{file.mode(), oid}
		if bounded && original.oid != current.oid {
			changedBytes += len(file.data)
			if changedBytes > attemptSnapshotBytes {
				return failure(ports.ErrArtifactTooLarge, "attempt snapshot exceeds the changed content limit")
			}
		}
		p.entries[name] = current
		rows = append(rows, [3]string{hex.EncodeToString([]byte(name)), current.mode, sha(file.data)})
		if write && original.oid != current.oid {
			if expected != nil && expected[name] != current {
				return failure(ports.ErrProductChanged, "raw worktree changed")
			}
			written, err := git(ctx, wt.Path, env, file.data, "hash-object", "-w", "--stdin")
			if err != nil || strings.TrimSpace(string(written)) != oid {
				return failure(ports.ErrHostGitFailed, "raw Git blob could not be written")
			}
		}
		return nil
	})
	if err != nil {
		return p, err
	}
	payload, err := canonical([]any{"host-git-v1", wt.Base, rows})
	if err != nil {
		return p, err
	}
	p.id = ports.ProductID("product-" + sha(payload))
	return p, nil
}

type gitlinkObservation struct{ head, commit string }

func observedGitlink(ctx context.Context, rootFD int, wt ports.Worktree, gitDir, name string, expected unix.Stat_t, indexedOID string) (gitlinkObservation, error) {
	parent, leaf, err := parentFD(rootFD, name)
	if err != nil {
		return gitlinkObservation{}, err
	}
	defer unix.Close(parent)
	checkout, err := unix.Openat(parent, leaf, directoryOpenFlags, 0)
	if err != nil {
		return gitlinkObservation{}, err
	}
	defer unix.Close(checkout)
	var actual unix.Stat_t
	if err = unix.Fstat(checkout, &actual); err != nil {
		return gitlinkObservation{}, err
	}
	if actual.Dev != expected.Dev || actual.Ino != expected.Ino {
		return gitlinkObservation{}, failure(ports.ErrProductChanged, "submodule checkout changed during observation")
	}
	gitFD, err := unix.Openat(checkout, ".git", directoryOpenFlags, 0)
	gitPath := filepath.Join(wt.Path, name, ".git")
	if errors.Is(err, unix.ENOENT) {
		return gitlinkObservation{}, nil
	}
	if errors.Is(err, unix.ENOTDIR) {
		gitFD, gitPath, err = openGitlinkPointer(rootFD, wt, gitDir, name, checkout)
	}
	if err != nil {
		return gitlinkObservation{}, err
	}
	defer unix.Close(gitFD)
	commonFD := gitFD
	common, err := readGitlinkFile(gitFD, "commondir", 64<<10)
	if err == nil {
		commonFD, _, err = openGitlinkDirectory(rootFD, wt, gitDir, gitPath, strings.TrimRight(string(common), "\r\n"))
		if err != nil {
			return gitlinkObservation{}, err
		}
		defer unix.Close(commonFD)
	} else if !errors.Is(err, unix.ENOENT) {
		return gitlinkObservation{}, err
	}
	return gitlinkEvidence(ctx, gitFD, commonFD, len(indexedOID))
}

func openGitlinkPointer(rootFD int, wt ports.Worktree, gitDir, name string, checkout int) (int, string, error) {
	data, err := readGitlinkFile(checkout, ".git", 64<<10)
	if err != nil {
		return -1, "", err
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok {
		return -1, "", failure(ports.ErrInvalidEvidence, "invalid submodule gitfile")
	}
	return openGitlinkDirectory(rootFD, wt, gitDir, filepath.Join(wt.Path, name), target)
}

func openGitlinkDirectory(rootFD int, wt ports.Worktree, gitDir, base, target string) (int, string, error) {
	invalid := failure(ports.ErrInvalidEvidence, "submodule Git directory is invalid or outside the repository")
	if target == "" || strings.ContainsAny(target, "\x00\r\n") {
		return -1, "", invalid
	}
	absolute := filepath.IsAbs(target)
	if !absolute {
		// Git writes leading ../ components for absorbed submodules. Never
		// clean .. across a directory that would first require a lookup.
		for {
			if rest, ok := strings.CutPrefix(target, "./"); ok {
				target = strings.TrimLeft(rest, "/")
			} else if rest, ok := strings.CutPrefix(target, "../"); ok {
				target, base = strings.TrimLeft(rest, "/"), filepath.Dir(base)
			} else {
				break
			}
		}
		if target == ".." {
			base, target = filepath.Dir(base), ""
		}
	}
	for part := range strings.SplitSeq(target, "/") {
		if part == ".." {
			return -1, "", invalid
		}
	}
	if absolute {
		target = filepath.Clean(target)
	} else {
		target = filepath.Join(base, target)
	}
	if rel, err := filepath.Rel(wt.Path, target); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
		fd, err := openDirectoryAt(rootFD, rel)
		return fd, target, err
	}
	// Git can absorb submodule metadata into the common directory or the
	// admin directory of this verified linked worktree.
	for _, dir := range []string{string(wt.Task.Repository.Key), gitDir} {
		if filepath.IsAbs(dir) && strings.HasPrefix(target, filepath.Join(dir, "modules")+"/") {
			fd, err := openAbsoluteDirectory(target)
			return fd, target, err
		}
	}
	return -1, "", invalid
}

func openAbsoluteDirectory(path string) (int, error) {
	fsRoot, err := worktreeFD("/")
	if err != nil {
		return -1, err
	}
	defer unix.Close(fsRoot)
	return openDirectoryAt(fsRoot, strings.TrimPrefix(path, "/"))
}

func openDirectoryAt(rootFD int, path string) (int, error) {
	fd, err := unix.FcntlInt(uintptr(rootFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if path == "" {
		return fd, nil
	}
	for part := range strings.SplitSeq(path, "/") {
		next, err := unix.Openat(fd, part, directoryOpenFlags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func readGitlinkFile(dir int, leaf string, limit int64) ([]byte, error) {
	fd, err := unix.Openat(dir, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()
	var before, after unix.Stat_t
	if err = unix.Fstat(fd, &before); err != nil {
		return nil, err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size > limit {
		return nil, failure(ports.ErrInvalidEvidence, "submodule Git metadata is not a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if err = unix.Fstat(fd, &after); err != nil {
		return nil, err
	}
	if int64(len(data)) > limit || !sameMetadata(before, after) {
		return nil, failure(ports.ErrProductChanged, "submodule Git metadata changed during observation")
	}
	return data, nil
}

const reftableDummyHEAD = "ref: refs/heads/.invalid"

var errGitlinkReftable = errors.New("submodule uses reftable refs")

func gitlinkHEAD(dir, common int) (string, error) {
	data, err := readGitlinkFile(dir, "HEAD", 4096)
	if err == nil && strings.TrimRight(string(data), "\r\n") == reftableDummyHEAD {
		return "", errGitlinkReftable
	}
	for range 5 {
		if err != nil {
			return "", err
		}
		value := strings.TrimRight(string(data), "\r\n")
		ref, symbolic := strings.CutPrefix(value, "ref: ")
		if !symbolic {
			return value, nil
		}
		if !strings.HasPrefix(ref, "refs/") || !validPath(ref) || strings.Contains(ref, "..") ||
			strings.Contains(ref, "@{") || strings.ContainsAny(ref, " \r\n\t~^:?*[\\") {
			return "", failure(ports.ErrInvalidEvidence, "invalid submodule symbolic ref")
		}
		refs := common
		if strings.HasPrefix(ref, "refs/bisect/") || strings.HasPrefix(ref, "refs/worktree/") || strings.HasPrefix(ref, "refs/rewritten/") {
			refs = dir
		}
		parent, leaf, openErr := parentFD(refs, ref)
		err = openErr
		if err == nil {
			data, err = readGitlinkFile(parent, leaf, 4096)
			unix.Close(parent)
		}
		if errors.Is(err, unix.ENOENT) {
			packed, err := readGitlinkFile(refs, "packed-refs", 8<<20)
			if err != nil {
				return "", err
			}
			for line := range strings.SplitSeq(string(packed), "\n") {
				oid, name, _ := strings.Cut(line, " ")
				if name == ref {
					return oid, nil
				}
			}
			return "", failure(ports.ErrInvalidEvidence, "submodule symbolic ref is missing")
		}
	}
	return "", failure(ports.ErrInvalidEvidence, "submodule symbolic ref chain exceeds the observation limit")
}

func (r *Repository) Snapshot(ctx context.Context, wt ports.Worktree) (ports.Product, error) {
	_, gitDir, err := r.verifyLinkedWorktree(ctx, wt)
	if err != nil {
		return ports.Product{}, err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return ports.Product{}, err
	}
	product := ports.Product{Base: wt.Base, Branch: wt.Ref}
	if spec.Contract.CommitOnCompletion {
		raw, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
		product.ID = raw.id
		return product, err
	}
	current, err := fingerprintWithLimit(ctx, wt, spec.SharedEnvironmentLinks, -1, gitDir)
	if err != nil {
		return ports.Product{}, err
	}
	product.ID = ports.ProductID("product-" + current)
	return product, nil
}

// ObserveHostCheckCandidate binds the visible source bytes to the original base
// and the current HEAD. The tree is included only for a clean source snapshot.
func (r *Repository) ObserveHostCheckCandidate(ctx context.Context, wt ports.Worktree) (ports.HostCheckCandidate, error) {
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	wt, err := r.Verify(ctx, wt)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	raw, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	for _, file := range raw.entries {
		if file.mode == "160000" {
			return ports.HostCheckCandidate{}, failure(ports.ErrUnsupportedCapability, "host check source witness does not cover submodule content")
		}
	}
	head := string(*wt.Head)
	treeBytes, err := git(ctx, wt.Path, raw.env, nil, "ls-tree", "-rz", "--full-tree", head)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	headEntries, err := readEntries(treeBytes, false)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	out := ports.HostCheckCandidate{Base: wt.Base, Head: *wt.Head, SourceSHA: ports.SHA256(strings.TrimPrefix(string(raw.id), "product-"))}
	if maps.Equal(headEntries, raw.entries) {
		tree, err := gitText(ctx, wt.Path, raw.env, "rev-parse", "--verify", head+"^{tree}")
		if err != nil {
			return ports.HostCheckCandidate{}, err
		}
		out.Tree = ports.GitOID(tree)
	}
	current, err := r.Verify(ctx, wt)
	if err != nil {
		return ports.HostCheckCandidate{}, err
	}
	if *current.Head != out.Head {
		return ports.HostCheckCandidate{}, failure(ports.ErrProductChanged, "HEAD changed during host check source observation")
	}
	return out, nil
}

// MatchingHeadTree returns the HEAD tree when it matches the visible product.
// The comparison does not retain a tree or write Git objects.
func (r *Repository) MatchingHeadTree(ctx context.Context, wt ports.Worktree) (ports.GitOID, error) {
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return "", err
	}
	expectedHead := wt.Head
	wt, err = r.Verify(ctx, wt)
	if err != nil {
		return "", err
	}
	if expectedHead != nil && *wt.Head != *expectedHead {
		return "", nil
	}
	wt.Base = *wt.Head
	product, err := rawSnapshot(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
	if err != nil || !maps.Equal(product.baseline, product.entries) {
		return "", err
	}
	tree, err := gitText(ctx, wt.Path, product.env, "rev-parse", "--verify", string(wt.Base)+"^{tree}")
	return ports.GitOID(tree), err
}

func (r *Repository) MutationFingerprint(ctx context.Context, wt ports.Worktree) (ports.SHA256, error) {
	_, gitDir, err := r.verifyLinkedWorktree(ctx, wt)
	if err != nil {
		return "", err
	}
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return "", err
	}
	digest, err := fingerprintWithLimit(ctx, wt, spec.SharedEnvironmentLinks, -1, gitDir)
	return ports.SHA256(digest), err
}

// VerifyMutationFingerprint checks HEAD, the actual index and visible bytes
// independently of the publication product mode.
func (r *Repository) VerifyMutationFingerprint(ctx context.Context, wt ports.Worktree, before ports.SHA256) (ports.MutationWitness, error) {
	witness := ports.MutationWitness{Before: before, State: ports.ObservationUnknown}
	if !digestPattern.MatchString(string(before)) {
		return witness, failure(ports.ErrInvalidEvidence, "review mutation witness has no valid before digest")
	}
	after, err := r.MutationFingerprint(ctx, wt)
	if err != nil {
		return witness, err
	}
	witness.After, witness.State = &after, ports.ObservationWitnessed
	if after != before {
		return witness, failure(ports.ErrProductChanged, "reviewer changed the worktree, Git index or HEAD")
	}
	return witness, nil
}

func writeTree(ctx context.Context, root string, env []string, files entries) (ports.GitOID, error) {
	tmp, err := os.MkdirTemp("", "ato-retain-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env = append(append([]string(nil), env...), "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
	if _, err = git(ctx, root, env, nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	var rows bytes.Buffer
	for _, name := range sortedKeys(files) {
		row := files[name]
		fmt.Fprintf(&rows, "%s %s\t%s\x00", row.mode, row.oid, name)
	}
	if len(files) > 0 {
		if _, err = git(ctx, root, env, rows.Bytes(), "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	oid, err := gitText(ctx, root, env, "write-tree")
	return ports.GitOID(oid), err
}
