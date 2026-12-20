package gitops

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

type WorktreeArchive struct {
	Repository *Repository
	Directory  string
}

var archiveName = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func (a WorktreeArchive) directory(wt ports.Worktree) string {
	if a.Directory != "" {
		return a.Directory
	}
	return filepath.Join(filepath.Dir(filepath.Dir(wt.Path)), "worktree-archives")
}

func (a WorktreeArchive) Path(wt ports.Worktree, loc ports.ArchiveLocation) string {
	return filepath.Join(a.directory(wt), loc.Name)
}

func archiveBindingError() error {
	return failure(ports.ErrBindingChanged, "archive path or Git metadata changed")
}

func archiveIOError() error {
	return failure(ports.ErrCleanupBlocked, "archive storage is unavailable or the atomic move failed")
}

// Open each directory component without following symlinks. The effect uses
// these descriptors directly and verifies the directory paths again before commit.
func openArchiveDir(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, archiveBindingError()
	}
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if name == "" {
			continue
		}
		next, err := unix.Openat(fd, name, flags, 0)
		unix.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}

func dirID(file *os.File, private bool) (ports.FileIdentity, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &st); err != nil {
		return ports.FileIdentity{}, err
	}
	if private && (int(st.Uid) != os.Geteuid() || st.Mode&0077 != 0) {
		return ports.FileIdentity{}, archiveBindingError()
	}
	return ports.FileIdentity{Device: uint64(st.Dev), Inode: st.Ino}, nil
}

func entryID(dir *os.File, name string) (ports.FileIdentity, error) {
	var st unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return ports.FileIdentity{}, nil
	}
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != os.Geteuid() {
		return ports.FileIdentity{}, archiveBindingError()
	}
	return ports.FileIdentity{Device: uint64(st.Dev), Inode: st.Ino}, nil
}

func archiveFile(dir *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, archiveBindingError()
	}
	return f, nil
}

func archiveDigest(dir *os.File, name string) (ports.SHA256, error) {
	f, err := archiveFile(dir, name)
	if errors.Is(err, unix.ENOENT) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return ports.SHA256(hex.EncodeToString(h.Sum(nil))), nil
}

func archiveText(dir *os.File, name string) (string, error) {
	f, err := archiveFile(dir, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil || len(raw) == 64<<10 {
		return "", archiveBindingError()
	}
	return strings.TrimSuffix(string(raw), "\n"), nil
}

func (a WorktreeArchive) openDirectories(wt ports.Worktree, create bool) (src, vault *os.File, err error) {
	if err := a.Repository.binding(wt); err != nil {
		return nil, nil, err
	}
	checkoutDir, directory := filepath.Dir(wt.Path), a.directory(wt)
	if filepath.Dir(directory) != filepath.Dir(checkoutDir) ||
		platform.PathWithin(directory, wt.Task.Repository.Root) || platform.PathWithin(directory, string(wt.Task.Repository.Key)) {
		return nil, nil, archiveBindingError()
	}
	src, err = openArchiveDir(checkoutDir)
	if err != nil {
		return nil, nil, archiveBindingError()
	}
	source := src
	defer func() {
		if err != nil {
			source.Close()
		}
	}()
	if create && checkoutDir == a.Repository.WorktreesDir {
		state, err := openArchiveDir(filepath.Dir(directory))
		if err != nil {
			return src, nil, archiveBindingError()
		}
		defer state.Close()
		if err = unix.Mkdirat(int(state.Fd()), filepath.Base(directory), 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return src, nil, archiveIOError()
		}
		if err = state.Sync(); err != nil {
			return src, nil, archiveIOError()
		}
	}
	vault, err = openArchiveDir(directory)
	if err != nil {
		return src, nil, archiveBindingError()
	}
	return src, vault, nil
}

func (a WorktreeArchive) Prepare(ctx context.Context, wt ports.Worktree) (loc ports.ArchiveLocation, err error) {
	src, vault, err := a.openDirectories(wt, true)
	if err != nil {
		return loc, err
	}
	defer src.Close()
	defer vault.Close()
	loc.Name = rand.Text()
	loc.Source, err = dirID(src, true)
	if err != nil {
		return loc, archiveBindingError()
	}
	loc.Vault, err = dirID(vault, true)
	if err != nil || loc.Vault.Device != loc.Source.Device {
		return loc, archiveIOError()
	}
	loc.Checkout, err = entryID(src, filepath.Base(wt.Path))
	if err != nil || loc.Checkout.Inode == 0 || loc.Checkout.Device != loc.Source.Device {
		return loc, archiveBindingError()
	}
	loc.Head, err = a.Repository.branchHead(ctx, wt)
	if err != nil {
		return loc, err
	}
	loc.GitDir, err = gitText(ctx, wt.Path, nil, "rev-parse", "--absolute-git-dir")
	if err != nil || filepath.Dir(loc.GitDir) != filepath.Join(string(wt.Task.Repository.Key), "worktrees") {
		return loc, archiveBindingError()
	}
	admin, err := openArchiveDir(loc.GitDir)
	if err != nil {
		return loc, archiveBindingError()
	}
	defer admin.Close()
	loc.Admin, err = dirID(admin, false)
	if err != nil {
		return loc, archiveBindingError()
	}
	loc.Index, err = archiveDigest(admin, "index")
	if err != nil {
		return loc, archiveBindingError()
	}
	loc.ExistingLock, err = archiveDigest(admin, "locked")
	if err != nil {
		return loc, archiveBindingError()
	}
	if err := a.verifyArchive(ctx, wt, loc, admin, wt.Path, false); err != nil {
		return loc, err
	}
	if actual, err := entryID(src, filepath.Base(wt.Path)); err != nil || actual != loc.Checkout {
		return loc, archiveBindingError()
	}
	return loc, nil
}

func (a WorktreeArchive) verifyArchive(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File, checkout string, restoring bool) error {
	repo := wt.Task.Repository
	if err := verifyRoot(ctx, repo.Root, repo.Key); err != nil {
		return err
	}
	ref := branchRef(taskID(wt.Task))
	if err := directRef(ctx, repo.Root, ref); err != nil {
		return err
	}
	head, err := gitText(ctx, repo.Root, nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || head != string(loc.Head) {
		return archiveBindingError()
	}
	dir, err := openArchiveDir(checkout)
	if err != nil {
		return archiveBindingError()
	}
	defer dir.Close()
	id, err := dirID(dir, false)
	if err != nil || id != loc.Checkout {
		return archiveBindingError()
	}
	marker, err := archiveText(dir, ".git")
	pointer, ok := strings.CutPrefix(marker, "gitdir: ")
	if err != nil || !ok || linkedArchivePath(wt.Path, pointer) != loc.GitDir {
		return archiveBindingError()
	}
	back, err := archiveText(admin, "gitdir")
	if err != nil || linkedArchivePath(loc.GitDir, back) != filepath.Join(wt.Path, ".git") {
		return archiveBindingError()
	}
	common, err := archiveText(admin, "commondir")
	if err != nil || linkedArchivePath(loc.GitDir, common) != string(repo.Key) {
		return archiveBindingError()
	}
	symbolic, err := archiveText(admin, "HEAD")
	if err != nil || symbolic != "ref: "+ref {
		return archiveBindingError()
	}
	if err := unix.Fstatat(int(admin.Fd()), "index.lock", &unix.Stat_t{}, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, unix.ENOENT) {
		return failure(ports.ErrBusy, "worktree index is locked")
	}
	index, err := archiveDigest(admin, "index")
	if err != nil || index != loc.Index && !(restoring && index == "") {
		return archiveBindingError()
	}
	return nil
}

func linkedArchivePath(base, path string) string {
	if !filepath.IsAbs(path) && path != "" {
		return filepath.Join(base, path)
	}
	return path
}

func (a WorktreeArchive) Archive(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, recorded bool) error {
	return a.move(ctx, wt, loc, false, recorded)
}

func (a WorktreeArchive) Restore(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation) error {
	return a.move(ctx, wt, loc, true, false)
}

// VerifyArchived is read-only, including when recovery material is missing.
func (a WorktreeArchive) VerifyArchived(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation) error {
	common := string(wt.Task.Repository.Key)
	if !archiveName.MatchString(loc.Name) || !oidPattern.MatchString(string(loc.Head)) ||
		filepath.Dir(loc.GitDir) != filepath.Join(common, "worktrees") {
		return archiveBindingError()
	}
	if checkout, err := a.Repository.InspectCleanup(ctx, wt); err != nil || checkout.Present || checkout.PrunableHead != "" {
		return archiveBindingError()
	}
	src, vault, err := a.openDirectories(wt, false)
	if err != nil {
		return err
	}
	defer src.Close()
	defer vault.Close()
	sourceID, sourceErr := dirID(src, true)
	vaultID, vaultErr := dirID(vault, true)
	live, liveErr := entryID(src, filepath.Base(wt.Path))
	if sourceErr != nil || vaultErr != nil || liveErr != nil || sourceID != loc.Source || vaultID != loc.Vault ||
		live != (ports.FileIdentity{}) {
		return archiveBindingError()
	}
	if _, err := os.Lstat(loc.GitDir); !errors.Is(err, os.ErrNotExist) {
		return archiveBindingError()
	}
	admin, err := openArchiveDir(filepath.Join(common, worktreeArchiveVault, loc.Name))
	if err != nil {
		return archiveBindingError()
	}
	defer admin.Close()
	if id, err := dirID(admin, false); err != nil || id != loc.Admin {
		return archiveBindingError()
	}
	if err := a.verifyArchive(ctx, wt, loc, admin, a.Path(wt, loc), false); err != nil {
		return err
	}
	if err := protectArchive(ctx, wt, loc, admin, true, false, true); err != nil {
		return err
	}
	if index, err := archiveDigest(vault, loc.Name+".index"); err != nil || index != loc.Index {
		return archiveBindingError()
	}
	if err := rejectSharedCleanupIndex(admin.Name(), common); err != nil {
		return err
	}
	if err := a.Repository.VerifyCleanupObjects(ctx, wt.Task.Repository, []ports.GitOID{loc.Head}); err != nil {
		return err
	}
	needed, err := archiveStagedObjects(ctx, wt, loc, admin)
	if err != nil || len(needed) == 0 {
		return err
	}
	blobs, err := openArchiveBlobs(admin)
	if err != nil {
		return archiveBindingError()
	}
	defer blobs.Close()
	for _, oid := range sortedKeys(needed) {
		f, err := archiveFile(blobs, oid)
		if err != nil {
			return archiveBindingError()
		}
		err = hashArchiveBlob(ctx, wt.Task.Repository.Root, f, oid, "hash-object", "--stdin")
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (a WorktreeArchive) move(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, restore, recorded bool) error {
	if !archiveName.MatchString(loc.Name) || !oidPattern.MatchString(string(loc.Head)) ||
		filepath.Dir(loc.GitDir) != filepath.Join(string(wt.Task.Repository.Key), "worktrees") {
		return archiveBindingError()
	}
	src, vault, err := a.openDirectories(wt, false)
	if err != nil {
		return err
	}
	defer src.Close()
	defer vault.Close()
	sourceID, sourceErr := dirID(src, true)
	vaultID, vaultErr := dirID(vault, true)
	if sourceErr != nil || vaultErr != nil || sourceID != loc.Source || vaultID != loc.Vault {
		return archiveBindingError()
	}
	admin, err := archiveRegistry(ctx, wt, loc, false)
	if err != nil {
		return archiveBindingError()
	}
	defer admin.Close()
	if id, err := dirID(admin, false); err != nil || id != loc.Admin {
		return archiveBindingError()
	}

	name, archived := filepath.Base(wt.Path), a.Path(wt, loc)
	from, to, fromName, toName := src, vault, name, loc.Name
	if restore {
		from, to, fromName, toName = vault, src, loc.Name, name
	}
	matches := func(dir *os.File, name string, id ports.FileIdentity) bool {
		actual, err := entryID(dir, name)
		return err == nil && actual == id
	}
	absent := ports.FileIdentity{}
	moved := matches(from, fromName, absent) && matches(to, toName, loc.Checkout)
	if !moved && (recorded || !matches(from, fromName, loc.Checkout) || !matches(to, toName, absent)) {
		return archiveBindingError()
	}
	current := filepath.Join(from.Name(), fromName)
	if moved {
		current = filepath.Join(to.Name(), toName)
	}
	if err := a.verifyArchive(ctx, wt, loc, admin, current, restore); err != nil {
		return err
	}
	// A preexisting lock stays with the checkout. Otherwise the archive's
	// own lock protects the admin directory and index from Git pruning.
	if err := protectArchive(ctx, wt, loc, admin, moved, restore, recorded); err != nil {
		return err
	}
	if err := preserveArchiveIndex(admin, vault, loc, moved, restore); err != nil {
		return err
	}
	if recorded && admin.Name() == loc.GitDir {
		return archiveBindingError()
	}
	if restore {
		if err := restoreArchiveIndex(admin, vault, loc); err != nil {
			return err
		}
	}
	restoredBlobs, err := archiveStaged(ctx, wt, loc, admin, restore, moved)
	if err != nil {
		return err
	}
	if recorded {
		return nil
	}
	if restore && admin.Name() != loc.GitDir {
		live, err := archiveRegistry(ctx, wt, loc, true)
		if err != nil {
			return err
		}
		defer live.Close()
		admin = live
	}
	if !moved {
		if err := errors.Join(admin.Sync(), vault.Sync()); err != nil {
			return archiveIOError()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !matches(from, fromName, loc.Checkout) || !matches(to, toName, absent) {
			return archiveBindingError()
		}
		if err := renameArchive(int(from.Fd()), fromName, int(to.Fd()), toName); err != nil {
			return archiveIOError()
		}
	}
	if !matches(from, fromName, absent) || !matches(to, toName, loc.Checkout) {
		return archiveBindingError()
	}
	for _, dir := range []*os.File{src, vault, admin} {
		current, err := openArchiveDir(dir.Name())
		if err != nil {
			return archiveBindingError()
		}
		before, firstErr := dir.Stat()
		after, secondErr := current.Stat()
		current.Close()
		if firstErr != nil || secondErr != nil || !os.SameFile(before, after) {
			return archiveBindingError()
		}
		if err := dir.Sync(); err != nil {
			return archiveIOError()
		}
	}
	destination := archived
	if restore {
		destination = wt.Path
	}
	if err := a.verifyArchive(ctx, wt, loc, admin, destination, false); err != nil {
		return err
	}
	if restore {
		if err := releaseArchive(ctx, wt, loc, admin, restoredBlobs); err != nil {
			return err
		}
		if err := unix.Unlinkat(int(vault.Fd()), loc.Name+".index", 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return archiveIOError()
		}
		if err := vault.Sync(); err != nil {
			return archiveIOError()
		}
		return nil
	}
	return parkArchiveRegistration(wt, loc, admin)
}

func lockReason(loc ports.ArchiveLocation) string {
	return "ATO worktree archive " + loc.Name
}

func verifyArchiveLock(admin *os.File, loc ports.ArchiveLocation) (bool, error) {
	if loc.ExistingLock != "" {
		digest, err := archiveDigest(admin, "locked")
		if err != nil || digest != loc.ExistingLock {
			return false, archiveBindingError()
		}
		return true, nil
	}
	text, err := archiveText(admin, "locked")
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil || text != lockReason(loc) {
		return false, archiveBindingError()
	}
	return true, nil
}

func publishArchiveFile(dir *os.File, name, temporary string, contents io.Reader, digest ports.SHA256) error {
	fd := int(dir.Fd())
	// The temporary name is unique to this intent. A previous process may
	// have died before publishing the complete file.
	if err := unix.Unlinkat(fd, temporary, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return archiveIOError()
	}
	tmp, err := unix.Openat(fd, temporary, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return archiveIOError()
	}
	defer unix.Unlinkat(fd, temporary, 0)
	f := os.NewFile(uintptr(tmp), temporary)
	h := sha256.New()
	_, writeErr := io.Copy(io.MultiWriter(f, h), contents)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return archiveIOError()
	}
	if digest != "" && string(digest) != hex.EncodeToString(h.Sum(nil)) {
		return archiveBindingError()
	}
	if err := renameArchive(fd, temporary, fd, name); err != nil {
		return archiveIOError()
	}
	if err := dir.Sync(); err != nil {
		return archiveIOError()
	}
	return nil
}

func preserveArchiveIndex(admin, vault *os.File, loc ports.ArchiveLocation, moved, restore bool) error {
	name := loc.Name + ".index"
	digest, err := archiveDigest(vault, name)
	if err != nil {
		return archiveBindingError()
	}
	if digest == loc.Index || digest == "" && restore && moved {
		return nil
	}
	// The original vaulted index is also a valid recovery source: publication verifies its recorded hash.
	if digest != "" {
		return archiveBindingError()
	}
	index, err := archiveFile(admin, "index")
	if err != nil {
		return archiveBindingError()
	}
	defer index.Close()
	return publishArchiveFile(vault, name, name+".tmp", index, loc.Index)
}

func restoreArchiveIndex(admin, vault *os.File, loc ports.ArchiveLocation) error {
	digest, err := archiveDigest(admin, "index")
	if err != nil || digest != "" && digest != loc.Index {
		return archiveBindingError()
	}
	if digest == loc.Index {
		return nil
	}
	index, err := archiveFile(vault, loc.Name+".index")
	if err != nil {
		return archiveBindingError()
	}
	defer index.Close()
	return publishArchiveFile(admin, "index", "ato-archive-index-"+loc.Name, index, loc.Index)
}

func archivePin(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation) (ref string, exists bool, err error) {
	root := wt.Task.Repository.Root
	ref = "refs/ato/worktree-archives/" + loc.Name
	if err := directRef(ctx, root, ref); err != nil {
		return ref, false, err
	}
	out, code, err := gitLimit(ctx, root, nil, nil, 128, "rev-parse", "--verify", "--quiet", ref)
	if code == 1 {
		return ref, false, nil
	}
	if err != nil || strings.TrimSpace(string(out)) != string(loc.Head) {
		return ref, false, archiveBindingError()
	}
	return ref, true, nil
}

func protectArchive(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File, moved, restore, recorded bool) error {
	locked, err := verifyArchiveLock(admin, loc)
	if err != nil {
		return err
	}
	ref, pinned, err := archivePin(ctx, wt, loc)
	if err != nil {
		return err
	}
	if restore && moved {
		// A lost restore receipt can leave either protection already released.
		return nil
	}
	if recorded || moved || restore {
		if !locked || !pinned {
			return archiveBindingError()
		}
		return nil
	}
	if !locked {
		body := strings.NewReader(lockReason(loc) + "\n")
		if err := publishArchiveFile(admin, "locked", "ato-archive-lock-"+loc.Name, body, ""); err != nil {
			return err
		}
	}
	if !pinned {
		_, err := git(ctx, wt.Task.Repository.Root, nil, nil, "-c", "core.fsync=reference", "update-ref", "--no-deref",
			ref, string(loc.Head), strings.Repeat("0", len(loc.Head)))
		if err != nil {
			return archiveIOError()
		}
	}
	return nil
}

func releaseArchive(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File, restoredBlobs map[string]ports.FileIdentity) error {
	ref, pinned, err := archivePin(ctx, wt, loc)
	if err != nil {
		return err
	}
	locked, err := verifyArchiveLock(admin, loc)
	if err != nil {
		return err
	}
	// The checkout and its index are registered again, so Git can retain
	// these objects while we check them and release the recovery copies.
	for _, oid := range sortedKeys(restoredBlobs) {
		if err := verifyStoredArchiveBlob(ctx, wt.Task.Repository.Root, string(wt.Task.Repository.Key), oid); err != nil {
			return err
		}
	}
	if err := removeArchiveBlobs(admin, loc.Name, restoredBlobs); err != nil {
		return err
	}
	if pinned {
		if _, err := git(ctx, wt.Task.Repository.Root, nil, nil, "-c", "core.fsync=reference", "update-ref", "--no-deref",
			"-d", ref, string(loc.Head)); err != nil {
			return archiveIOError()
		}
	}
	if locked && loc.ExistingLock == "" {
		if err := unix.Unlinkat(int(admin.Fd()), "locked", 0); err != nil {
			return archiveIOError()
		}
	}
	if err := admin.Sync(); err != nil {
		return archiveIOError()
	}
	return nil
}
