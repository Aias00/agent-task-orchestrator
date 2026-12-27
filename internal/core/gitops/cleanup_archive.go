package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// CleanupSnapshot describes one registered checkout and its exact recoverable
// contents. Index bytes are included independently of the visible files.
type CleanupSnapshot struct {
	Present      bool
	PrunableHead ports.GitOID
	Head         ports.GitOID
	Digest       ports.SHA256
	Changes      []string
	Committed    []string

	gitdir  string
	admin   fs.FileInfo
	root    fs.FileInfo
	marker  fs.FileInfo
	locked  bool
	staged  []byte
	objects []string
}

var cleanupMetadata = []string{
	"index", "ORIG_HEAD", "MERGE_HEAD", "MERGE_MODE", "MERGE_MSG", "MERGE_RR",
	"AUTO_MERGE", "CHERRY_PICK_HEAD", "REVERT_HEAD", "SQUASH_MSG",
}

func (r *Repository) InspectCleanup(ctx context.Context, wt ports.Worktree) (CleanupSnapshot, error) {
	var s CleanupSnapshot
	if err := r.binding(wt); err != nil {
		return s, err
	}
	root := wt.Task.Repository.Root
	if err := verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
		return s, err
	}
	list, err := git(ctx, root, nil, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return s, err
	}
	listed, bound := false, false
	var fact WorktreeFact
	for i, row := range strings.Split(strings.TrimSuffix(string(list), "\x00"), "\x00\x00") {
		observed, path := parseWorktreeFact(row)
		if path == wt.Path {
			if listed {
				return s, failure(ports.ErrBindingChanged, "cleanup checkout has multiple registrations")
			}
			fact = observed
			listed = true
			bound = i != 0 && fact.Branch == wt.Ref && !fact.Bare && !fact.Detached
		} else if observed.Branch == wt.Ref {
			return s, failure(ports.ErrBindingChanged, "cleanup branch is checked out at another path")
		}
	}
	s.root, err = os.Lstat(wt.Path)
	if errors.Is(err, os.ErrNotExist) {
		if !listed {
			return s, nil
		}
		// Git suppresses the prunable flag for a checkout protected by an ATO
		// storage lock. binding has already verified that its volume is online.
		recoverable := !fact.Locked && fact.Prunable || fact.Locked && r.matchesStorageLock(wt, fact.lockReason)
		if bound && recoverable && fact.Head != "" {
			s.PrunableHead = ports.GitOID(fact.Head)
			return s, nil
		}
	}
	s.Present, s.locked = true, fact.Locked
	if err != nil || !bound || fact.Prunable || !s.root.IsDir() {
		return s, failure(ports.ErrCleanupBlocked, "cleanup checkout is missing or has an unverified registration")
	}
	s.Head, s.gitdir, err = r.verifiedBranchHead(ctx, wt)
	if err != nil {
		return s, err
	}
	s.marker, err = os.Lstat(filepath.Join(wt.Path, ".git"))
	if err != nil || !s.marker.Mode().IsRegular() {
		return s, failure(ports.ErrBindingChanged, "cleanup Git marker changed")
	}
	s.admin, err = os.Lstat(s.gitdir)
	if err != nil || !s.admin.IsDir() {
		return s, failure(ports.ErrBindingChanged, "cleanup Git metadata directory changed")
	}
	for _, name := range []string{"index.lock", "HEAD.lock", "config.worktree", "commondir.lock",
		"rebase-apply", "rebase-merge", "sequencer", "BISECT_START", "MERGE_AUTOSTASH"} {
		if _, err = os.Lstat(filepath.Join(s.gitdir, name)); !errors.Is(err, os.ErrNotExist) {
			return s, failure(ports.ErrCleanupBlocked, "checkout has a Git operation or index format requiring manual cleanup")
		}
	}
	if err := rejectSharedCleanupIndex(s.gitdir, string(wt.Task.Repository.Key)); err != nil {
		return s, err
	}
	if split, err := gitText(ctx, wt.Path, nil, "rev-parse", "--shared-index-path"); err != nil || split != "" {
		return s, failure(ports.ErrCleanupBlocked, "checkout uses an unsupported split index")
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return s, err
	}
	s.staged, err = git(ctx, wt.Path, env, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return s, err
	}
	s.objects = []string{string(s.Head), string(wt.Base)}
	for _, line := range nul(s.staged) {
		entry, _, ok := strings.Cut(line, "\t")
		fields := strings.Fields(entry)
		if !ok || len(fields) != 3 || fields[0] == "160000" || !oidPattern.MatchString(fields[1]) {
			return s, failure(ports.ErrCleanupBlocked, "checkout has a submodule or unsupported index entry")
		}
		s.objects = append(s.objects, fields[1])
	}
	for _, name := range []string{"ORIG_HEAD", "MERGE_HEAD", "AUTO_MERGE", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		raw, err := readRegular(filepath.Join(s.gitdir, name), 1<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || len(raw) == 0 {
			return s, failure(ports.ErrInvalidEvidence, "checkout operation metadata cannot be read")
		}
		for _, oid := range strings.Fields(string(raw)) {
			if !oidPattern.MatchString(oid) {
				return s, failure(ports.ErrInvalidEvidence, "checkout operation object is invalid")
			}
			s.objects = append(s.objects, oid)
		}
	}
	raw, err := git(ctx, wt.Path, env, nil, "-c", "core.untrackedCache=false", "status", "--porcelain=v1", "-z",
		"--untracked-files=all", "--ignored=matching", "--no-renames", "--ignore-submodules=all")
	if err != nil {
		return s, err
	}
	s.Changes = nul(raw)
	if s.Head != wt.Base {
		raw, err = git(ctx, wt.Path, env, nil, "diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv",
			string(wt.Base), string(s.Head), "--")
		if err != nil {
			return s, err
		}
		s.Committed = nul(raw)
	}
	s.Digest, err = cleanupContents(ctx, wt.Path, s.gitdir, "", s.Head)
	if err == nil && fact.Locked && !r.storageOwnsLock(wt, s.gitdir) {
		err = failure(ports.ErrCleanupBlocked, "cleanup checkout is locked")
	}
	return s, err
}

func cleanupContents(ctx context.Context, checkout, gitdir, dst string, head ports.GitOID) (ports.SHA256, error) {
	h := sha256.New()
	fmt.Fprintf(h, "ato-checkout-v1 %s\n", head)
	files, err := os.OpenRoot(checkout)
	if err != nil {
		return "", err
	}
	defer files.Close()
	info, err := files.Lstat(".")
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", failure(ports.ErrCleanupBlocked, "checkout filesystem identity is unavailable")
	}
	if err = cleanupFiles(ctx, h, files, ".", dst, uint64(stat.Dev)); err != nil {
		return "", err
	}
	metadata, err := os.OpenRoot(gitdir)
	if err != nil {
		return "", err
	}
	defer metadata.Close()
	fmt.Fprintln(h, "git-metadata")
	gitDst := ""
	if dst != "" {
		gitDst = filepath.Join(dst, ".git")
	}
	for _, path := range cleanupMetadata {
		info, err := metadata.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return "", failure(ports.ErrCleanupBlocked, "checkout has unsupported Git metadata")
		}
		if err = cleanupEntry(ctx, h, metadata, path, gitDst); err != nil {
			return "", err
		}
	}
	return ports.SHA256(fmt.Sprintf("%x", h.Sum(nil))), nil
}

func cleanupFiles(ctx context.Context, h hash.Hash, root *os.Root, dir, dst string, device uint64) error {
	f, err := root.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	list, err := f.ReadDir(-1)
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	slices.SortFunc(list, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, d := range list {
		path := filepath.Join(dir, d.Name())
		if path == ".git" {
			continue
		}
		if strings.EqualFold(d.Name(), ".git") {
			return failure(ports.ErrCleanupBlocked, "checkout contains nested Git metadata")
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || uint64(stat.Dev) != device {
			return failure(ports.ErrCleanupBlocked, "checkout crosses a filesystem boundary")
		}
		if err := copyCleanupEntry(ctx, h, root, path, dst, info); err != nil {
			return err
		}
		if info.IsDir() {
			if err := cleanupFiles(ctx, h, root, path, dst, device); err != nil {
				return err
			}
			if dst != "" {
				if err := os.Chmod(filepath.Join(dst, path), info.Mode().Perm()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func cleanupEntry(ctx context.Context, h hash.Hash, root *os.Root, path, dst string) error {
	info, err := root.Lstat(path)
	if err != nil {
		return err
	}
	return copyCleanupEntry(ctx, h, root, path, dst, info)
}

func copyCleanupEntry(ctx context.Context, h hash.Hash, root *os.Root, path, dst string, info fs.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mode := info.Mode()
	if mode&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return failure(ports.ErrCleanupBlocked, "checkout contains special permission bits")
	}
	fmt.Fprintf(h, "%q %o\n", path, mode)
	dest := filepath.Join(dst, filepath.FromSlash(path))
	switch {
	case mode.IsDir():
		if dst != "" {
			return os.Mkdir(dest, 0700)
		}
	case mode.Type() == fs.ModeSymlink:
		target, err := root.Readlink(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%q\n", target)
		if dst != "" {
			return os.Symlink(target, dest)
		}
	case mode.IsRegular():
		f, err := root.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) || mode != opened.Mode() {
			return failure(ports.ErrProductChanged, "checkout file was replaced during inspection")
		}
		content := sha256.New()
		var writer io.Writer = content
		var output *os.File
		if dst != "" {
			output, err = os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			defer output.Close()
			writer = io.MultiWriter(content, output)
		}
		n, err := io.Copy(writer, io.LimitReader(f, info.Size()+1))
		if err != nil {
			return err
		}
		after, err := f.Stat()
		if err != nil || info.Size() != n || !info.ModTime().Equal(after.ModTime()) || after.Mode() != mode {
			return failure(ports.ErrProductChanged, "checkout file changed during inspection")
		}
		fmt.Fprintf(h, "%d %x\n", n, content.Sum(nil))
		if output != nil {
			return errors.Join(output.Chmod(mode.Perm()), output.Sync())
		}
	default:
		return failure(ports.ErrCleanupBlocked, "checkout contains an unsupported filesystem entry")
	}
	return nil
}

// ArchiveCleanup materializes and checks an independent Git checkout before
// publishing it. A pending receipt can reuse the same archive after failure.
func (r *Repository) ArchiveCleanup(ctx context.Context, wt ports.Worktree, parent ports.TaskID, s CleanupSnapshot, commits []ports.GitOID) (string, error) {
	if err := r.binding(wt); err != nil {
		return "", err
	}
	if !taskPattern.MatchString(string(parent)) || !filepath.IsAbs(r.ArtifactsDir) ||
		platform.PathWithin(r.ArtifactsDir, wt.Task.Repository.Root) || platform.PathWithin(r.ArtifactsDir, filepath.Dir(wt.Path)) || !digestPattern.MatchString(string(s.Digest)) {
		return "", failure(ports.ErrBindingChanged, "cleanup archive placement is invalid")
	}
	dir := filepath.Join(r.ArtifactsDir, "cleanup", string(parent))
	if err := privateDir(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, string(taskID(wt.Task))+"-"+string(s.Digest))
	if _, err := os.Lstat(path); err == nil {
		if err := verifyCleanupArchive(ctx, path, s, commits); err != nil {
			return "", err
		}
		return path, syncCleanupParents(dir, r.ArtifactsDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	scratch, err := os.MkdirTemp(dir, ".prepare-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	format, err := gitText(ctx, wt.Path, nil, "rev-parse", "--show-object-format")
	if err != nil || format != "sha1" && format != "sha256" {
		return "", failure(ports.ErrInvalidEvidence, "checkout has an unsupported object format")
	}
	if _, err = git(ctx, scratch, nil, nil, "init", "--quiet", "--template=", "--object-format="+format); err != nil {
		return "", err
	}
	if err = os.WriteFile(filepath.Join(scratch, ".git", "HEAD"), []byte(string(s.Head)+"\n"), 0600); err != nil {
		return "", err
	}
	if digest, err := cleanupContents(ctx, wt.Path, s.gitdir, scratch, s.Head); err != nil || digest != s.Digest {
		return "", errors.Join(err, failure(ports.ErrProductChanged, "checkout changed while copying the archive"))
	}
	objects := make(map[string]bool)
	for _, oid := range s.objects {
		objects[oid] = true
	}
	for _, oid := range commits {
		objects[string(oid)] = true
	}
	if err = packCleanupObjects(ctx, wt.Path, scratch, sortedKeys(objects)); err != nil {
		return "", err
	}
	for _, oid := range commits {
		if _, err = git(ctx, scratch, nil, nil, "update-ref", "--no-deref", "refs/ato/retained/"+string(oid), string(oid)); err != nil {
			return "", err
		}
	}
	if err = verifyCleanupArchive(ctx, scratch, s, commits); err != nil {
		return "", err
	}
	if err = syncCleanupArchive(scratch); err != nil {
		return "", err
	}
	if err = os.Rename(scratch, path); err != nil {
		return "", err
	}
	return path, syncCleanupParents(dir, r.ArtifactsDir)
}

func packCleanupObjects(ctx context.Context, source, archive string, objects []string) error {
	// Git stages named packs in the source object store before renaming
	// them. Stream the pack so index-pack writes on the archive volume.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	pack := gitCommand(ctx, source, nil, "pack-objects", "--stdout", "--revs")
	pack.Stdin = strings.NewReader(strings.Join(objects, "\n") + "\n")
	pack.Stdout = writer
	index := gitCommand(ctx, archive, nil, "-c", "core.fsync=all", "index-pack", "--stdin")
	index.Stdin = reader
	if err := index.Start(); err != nil {
		return err
	}
	_ = reader.Close()
	err = pack.Start()
	_ = writer.Close()
	if err != nil {
		cancel()
		return errors.Join(err, index.Wait())
	}
	err = errors.Join(pack.Wait(), index.Wait())
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func verifyCleanupArchive(ctx context.Context, path string, s CleanupSnapshot, commits []ports.GitOID) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return failure(ports.ErrInvalidEvidence, "cleanup archive path changed")
	}
	gitdir := filepath.Join(path, ".git")
	if err := filepath.WalkDir(gitdir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && !entry.Type().IsRegular() ||
			filepath.Base(name) == "alternates" || filepath.Base(name) == "http-alternates" {
			return failure(ports.ErrInvalidEvidence, "cleanup archive Git database is not independent")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := verifyRoot(ctx, path, ports.RepoKey(gitdir)); err != nil {
		return err
	}
	head, err := gitText(ctx, path, nil, "rev-parse", "--verify", "HEAD")
	if err != nil || head != string(s.Head) {
		return failure(ports.ErrInvalidEvidence, "cleanup archive HEAD failed verification")
	}
	digest, err := cleanupContents(ctx, path, gitdir, "", s.Head)
	if err != nil || digest != s.Digest {
		return failure(ports.ErrInvalidEvidence, "cleanup archive bytes failed verification")
	}
	staged, err := git(ctx, path, nil, nil, "ls-files", "--stage", "-z")
	if err != nil || s.staged != nil && !bytes.Equal(staged, s.staged) {
		return failure(ports.ErrInvalidEvidence, "cleanup archive index failed verification")
	}
	// Check both the raw index objects and the historical commits.
	args := []string{"fsck", "--full", "--no-reflogs", "--no-dangling", "--cache", string(s.Head)}
	for _, oid := range commits {
		args = append(args, string(oid))
	}
	if _, err := git(ctx, path, nil, nil, args...); err != nil {
		return failure(ports.ErrInvalidEvidence, "cleanup archive Git objects failed verification")
	}
	for _, name := range []string{"ORIG_HEAD", "MERGE_HEAD", "AUTO_MERGE", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		raw, err := os.ReadFile(filepath.Join(gitdir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, oid := range strings.Fields(string(raw)) {
			if !oidPattern.MatchString(oid) {
				return failure(ports.ErrInvalidEvidence, "cleanup archive has invalid operation metadata")
			}
			if _, err := git(ctx, path, nil, nil, "cat-file", "-t", oid); err != nil {
				return failure(ports.ErrInvalidEvidence, "cleanup archive operation object is unavailable")
			}
		}
	}
	return nil
}

func syncCleanupArchive(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return err
		}
		return syncCleanupPath(path)
	})
}

func syncCleanupParents(dir, stop string) error {
	for {
		if err := syncCleanupPath(dir); err != nil {
			return err
		}
		if dir == stop {
			return syncCleanupPath(filepath.Dir(stop))
		}
		dir = filepath.Dir(dir)
	}
}

func syncCleanupPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (r *Repository) VerifyCleanupArchive(ctx context.Context, wt ports.Worktree, parent ports.TaskID, path string, head ports.GitOID, digest ports.SHA256, commits []ports.GitOID) error {
	expected := filepath.Join(r.ArtifactsDir, "cleanup", string(parent), string(taskID(wt.Task))+"-"+string(digest))
	if !digestPattern.MatchString(string(digest)) || !oidPattern.MatchString(string(head)) || path != expected {
		return failure(ports.ErrInvalidEvidence, "cleanup archive receipt is invalid")
	}
	return verifyCleanupArchive(ctx, path, CleanupSnapshot{Head: head, Digest: digest}, commits)
}

// CheckUse probes both directories that Git removes for a linked checkout.
func (s CleanupSnapshot) CheckUse(ctx context.Context, wt ports.Worktree, check func(context.Context, string) error) error {
	if err := check(ctx, wt.Path); err != nil {
		return err
	}
	return check(ctx, s.gitdir)
}

func rejectSharedCleanupIndex(dirs ...string) error {
	for _, dir := range dirs {
		names, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, name := range names {
			// Git refreshes shared-index timestamps when it opens an index.
			if strings.HasPrefix(name.Name(), "sharedindex.") {
				return failure(ports.ErrCleanupBlocked, "checkout may use a split index")
			}
		}
	}
	return nil
}

func (r *Repository) RemoveArchivedCheckout(ctx context.Context, wt ports.Worktree, s CleanupSnapshot, registration *ports.CleanupRegistration) error {
	return r.removeArchivedCheckout(ctx, wt, s, registration, false)
}

func (r *Repository) removeArchivedCheckout(ctx context.Context, wt ports.Worktree, s CleanupSnapshot, registration *ports.CleanupRegistration, strict bool) error {
	current, err := r.InspectCleanup(ctx, wt)
	if err != nil {
		return err
	}
	if !current.Present || current.Head != s.Head || current.Digest != s.Digest || current.gitdir != s.gitdir ||
		!os.SameFile(current.root, s.root) || !os.SameFile(current.marker, s.marker) || !os.SameFile(current.admin, s.admin) {
		return failure(ports.ErrProductChanged, "checkout changed after the archive was prepared")
	}
	if registration != nil {
		actual, err := current.Registration(wt)
		if err != nil || actual != *registration {
			return cleanupRegistrationChanged()
		}
	}
	if err = r.remove(ctx, wt, strict); err != nil {
		return err
	}
	after, err := r.InspectCleanup(ctx, wt)
	if err != nil {
		return err
	}
	if after.Present || after.PrunableHead != "" {
		return failure(ports.ErrRequestUnresolved, "checkout removal could not be verified")
	}
	return nil
}

// KeepCleanupCommit pins a previously bound object without changing any
// existing workflow product reference or the task branch.
func (r *Repository) KeepCleanupCommit(ctx context.Context, repo ports.Repository, parent ports.TaskID, commit, tree ports.GitOID, pin bool) error {
	if !taskPattern.MatchString(string(parent)) || !oidPattern.MatchString(string(commit)) ||
		tree != "" && !oidPattern.MatchString(string(tree)) || verifyRoot(ctx, repo.Root, repo.Key) != nil {
		return failure(ports.ErrInvalidEvidence, "cleanup commit binding is invalid")
	}
	resolved, err := gitText(ctx, repo.Root, nil, "rev-parse", "--verify", string(commit)+"^{commit}")
	if err != nil || resolved != string(commit) {
		return failure(ports.ErrInvalidEvidence, "bound cleanup commit is unavailable")
	}
	if tree != "" {
		resolved, err = gitText(ctx, repo.Root, nil, "rev-parse", "--verify", string(commit)+"^{tree}")
		if err != nil || resolved != string(tree) {
			return failure(ports.ErrInvalidEvidence, "bound cleanup tree differs")
		}
	}
	if !pin {
		return nil
	}
	ref := "refs/ato/cleanup/" + string(parent) + "/" + string(commit)
	old, exit, err := gitLimit(ctx, repo.Root, nil, nil, 4096, "rev-parse", "--verify", "--quiet", ref)
	if exit == 1 {
		_, err = git(ctx, repo.Root, nil, nil, "-c", "core.fsync=all", "update-ref", "--no-deref", ref, string(commit), strings.Repeat("0", len(commit)))
		return err
	}
	if err != nil || string(old) != string(commit)+"\n" {
		return failure(ports.ErrInvalidEvidence, "cleanup retention reference differs")
	}
	return directRef(ctx, repo.Root, ref)
}

// VerifyCleanupObjects checks that the commits have a complete object graph
// in the bound repository before any checkout in the review is removed.
func (r *Repository) VerifyCleanupObjects(ctx context.Context, repo ports.Repository, commits []ports.GitOID) error {
	if len(commits) == 0 || verifyRoot(ctx, repo.Root, repo.Key) != nil {
		return failure(ports.ErrInvalidEvidence, "cleanup object binding is invalid")
	}
	args := []string{"fsck", "--connectivity-only", "--no-reflogs", "--no-dangling"}
	for _, commit := range commits {
		if !oidPattern.MatchString(string(commit)) {
			return failure(ports.ErrInvalidEvidence, "cleanup object binding is invalid")
		}
		args = append(args, string(commit))
	}
	if _, err := git(ctx, repo.Root, nil, nil, args...); err != nil {
		return failure(ports.ErrInvalidEvidence, "bound cleanup Git objects failed verification")
	}
	return nil
}
