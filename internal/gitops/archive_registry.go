package gitops

import (
	"bufio"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

const worktreeArchiveVault = "ato-worktree-archives"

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
	if err = unix.Mkdirat(int(common.Fd()), worktreeArchiveVault, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, err
	}
	if err = common.Sync(); err != nil {
		return nil, err
	}
	vault, err := openArchiveDir(filepath.Join(root, worktreeArchiveVault))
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
	vaultPath := filepath.Join(string(wt.Task.Repository.Key), worktreeArchiveVault)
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

func readArchiveIndexEntries(raw []byte) (map[string]bool, error) {
	blobs := make(map[string]bool)
	for _, line := range nul(raw) {
		header, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(header)
		if !ok || !validPath(name) || len(fields) != 3 {
			return nil, failure(ports.ErrHostGitFailed, "invalid Git index entry")
		}
		mode, oid, stage := fields[0], fields[1], fields[2]
		switch stage {
		case "0", "1", "2", "3":
		default:
			return nil, failure(ports.ErrHostGitFailed, "invalid Git index stage")
		}
		if (mode != "100644" && mode != "100755" && mode != "120000" && mode != "160000") || !oidPattern.MatchString(oid) {
			return nil, failure(ports.ErrHostGitFailed, "invalid Git mode or object ID")
		}
		if mode != "160000" {
			blobs[oid] = true
		}
	}
	return blobs, nil
}

const (
	archiveBlobsDir       = "ato-staged-blobs"
	archiveBlobTempPrefix = ".blob-"
)

func openArchiveBlobs(admin *os.File) (*os.File, error) {
	fd, err := unix.Openat(int(admin.Fd()), archiveBlobsDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	blobs := os.NewFile(uintptr(fd), archiveBlobsDir)
	if _, err := dirID(blobs, true); err != nil {
		blobs.Close()
		return nil, err
	}
	return blobs, nil
}

// Objects reachable only from a staged index cease to be Git GC roots once
// its registration moves. Keep private copies of just the staged blobs not
// already retained by the pinned HEAD tree.
func archiveStagedObjects(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File) (map[string]bool, error) {
	root := wt.Task.Repository.Root
	indexEnv := append(append([]string{}, gitEnvironment...), "GIT_INDEX_FILE="+filepath.Join(admin.Name(), "index"))
	raw, err := git(ctx, root, indexEnv, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	needed, err := readArchiveIndexEntries(raw)
	if err != nil {
		return nil, err
	}
	raw, err = git(ctx, root, nil, nil, "ls-tree", "-rz", string(loc.Head))
	if err != nil {
		return nil, err
	}
	tree, err := readEntries(raw, false)
	if err != nil {
		return nil, err
	}
	for _, e := range tree {
		if e.mode != "160000" {
			delete(needed, e.oid)
		}
	}
	return needed, nil
}

func archiveStaged(ctx context.Context, wt ports.Worktree, loc ports.ArchiveLocation, admin *os.File, restore, moved bool) (map[string]ports.FileIdentity, error) {
	needed, err := archiveStagedObjects(ctx, wt, loc, admin)
	if err != nil {
		return nil, err
	}
	if len(needed) == 0 {
		return nil, nil
	}
	root := wt.Task.Repository.Root
	if !restore {
		if err = unix.Mkdirat(int(admin.Fd()), archiveBlobsDir, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
	}
	// Cleanup starts after the checkout has moved back. A retry can find
	// some or all private copies gone, with the blobs back in Git's index roots.
	resuming := restore && moved
	blobs, err := openArchiveBlobs(admin)
	if err == nil {
		defer blobs.Close()
	} else if !resuming || !errors.Is(err, unix.ENOENT) {
		return nil, archiveBindingError()
	}
	var restored map[string]ports.FileIdentity
	if restore {
		restored = make(map[string]ports.FileIdentity, len(needed))
	}
	for _, oid := range sortedKeys(needed) {
		if !restore {
			if err := archiveBlob(ctx, root, blobs, loc.Name, oid); err != nil {
				return nil, err
			}
			continue
		}
		common := string(wt.Task.Repository.Key)
		if blobs != nil {
			id, err := restoreArchiveBlob(ctx, root, common, blobs, oid)
			if err == nil {
				restored[oid] = id
				continue
			}
			if !resuming || !errors.Is(err, unix.ENOENT) {
				return nil, err
			}
		}
		if err := verifyStoredArchiveBlob(ctx, root, common, oid); err != nil {
			return nil, err
		}
	}
	if blobs != nil {
		if err := blobs.Sync(); err != nil {
			return nil, err
		}
	}
	return restored, admin.Sync()
}

func archiveBlobGit(ctx context.Context, root string, stdin *os.File, stdout io.Writer, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Match the Git safety flags in gitLimit while streaming blob data.
	prefix := []string{"-C", root, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "protocol.allow=never", "-c", "core.pager=cat"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(prefix, args...)...)
	cmd.Env = gitEnvironment
	if stdin != nil {
		cmd.Stdin = stdin
	}
	cmd.Stdout = stdout
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func archiveBlob(ctx context.Context, root string, blobs *os.File, archive, oid string) error {
	f, err := archiveFile(blobs, oid)
	if errors.Is(err, unix.ENOENT) {
		fd := int(blobs.Fd())
		tmpName := archiveBlobTempPrefix + archive + "-" + rand.Text()
		tmpFD, err := unix.Openat(fd, tmpName, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		defer func() {
			if tmpName != "" {
				unix.Unlinkat(fd, tmpName, 0)
			}
		}()
		tmp := os.NewFile(uintptr(tmpFD), tmpName)
		err = archiveBlobGit(ctx, root, nil, tmp, "cat-file", "blob", oid)
		if err == nil {
			err = tmp.Sync()
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if err = renameArchive(fd, tmpName, fd, oid); err != nil {
			return err
		}
		tmpName = ""
		f, err = archiveFile(blobs, oid)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	defer f.Close()
	return hashArchiveBlob(ctx, root, f, oid, "hash-object", "--stdin")
}

func hashArchiveBlob(ctx context.Context, root string, f *os.File, oid string, args ...string) error {
	out := boundedBuffer{limit: 128}
	if err := archiveBlobGit(ctx, root, f, &out, args...); err != nil {
		return err
	}
	if strings.TrimSpace(out.buf.String()) != oid {
		return archiveBindingError()
	}
	return nil
}

func restoreArchiveBlob(ctx context.Context, root, common string, blobs *os.File, oid string) (ports.FileIdentity, error) {
	f, err := archiveFile(blobs, oid)
	if err != nil {
		return ports.FileIdentity{}, err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return ports.FileIdentity{}, err
	}
	if err := hashArchiveBlob(ctx, root, f, oid, "hash-object", "--stdin"); err != nil {
		return ports.FileIdentity{}, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return ports.FileIdentity{}, err
	}
	// Make Git sync newly written loose objects before releasing the recovery copy.
	if err := hashArchiveBlob(ctx, root, f, oid, "-c", "core.fsync=loose-object", "-c", "core.fsyncMethod=fsync",
		"hash-object", "--stdin", "-w"); err != nil {
		return ports.FileIdentity{}, err
	}
	if err := ensureLocalArchiveBlob(ctx, root, common, f, oid); err != nil {
		return ports.FileIdentity{}, err
	}
	return ports.FileIdentity{Device: uint64(st.Dev), Inode: st.Ino}, nil
}

func archiveBlobHasher(oid string) (hash.Hash, error) {
	switch len(oid) {
	case 2 * sha1.Size:
		return sha1.New(), nil
	case 2 * sha256.Size:
		return sha256.New(), nil
	default:
		return nil, archiveBindingError()
	}
}

func syncLooseArchiveBlob(common, oid string) (bool, error) {
	objects, err := openArchiveDir(filepath.Join(common, "objects"))
	if err != nil {
		return false, err
	}
	defer objects.Close()
	fd, err := unix.Openat(int(objects.Fd()), oid[:2], unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	shard := os.NewFile(uintptr(fd), oid[:2])
	defer shard.Close()
	file, err := archiveFile(shard, oid[2:])
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	// hash-object can skip writing a loose object that is already present.
	if err := file.Sync(); err != nil {
		return false, err
	}
	if err := shard.Sync(); err != nil {
		return false, err
	}
	if err := objects.Sync(); err != nil {
		return false, err
	}
	return true, nil
}

func hasObjectAlternates(common string) (bool, error) {
	objects, err := openArchiveDir(filepath.Join(common, "objects"))
	if err != nil {
		return false, err
	}
	defer objects.Close()
	infoFD, err := unix.Openat(int(objects.Fd()), "info", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(infoFD)
	var st unix.Stat_t
	err = unix.Fstatat(infoFD, "alternates", &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func blobInLocalPack(ctx context.Context, root, common, oid string) (bool, error) {
	packDir, err := openArchiveDir(filepath.Join(common, "objects", "pack"))
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer packDir.Close()
	names, err := packDir.Readdirnames(-1)
	if err != nil {
		return false, err
	}
	args := []string{"show-index"}
	if len(oid) == 2*sha256.Size {
		args = append(args, "--object-format=sha256")
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".idx") {
			continue
		}
		idxFile, err := archiveFile(packDir, name)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return false, err
		}
		pr, pw, pipeErr := os.Pipe()
		if pipeErr != nil {
			idxFile.Close()
			return false, pipeErr
		}
		cmdErrCh := make(chan error, 1)
		go func(in *os.File, out *os.File) {
			defer in.Close()
			defer out.Close()
			cmdErrCh <- archiveBlobGit(ctx, root, in, out, args...)
		}(idxFile, pw)
		found := false
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) >= 2 && fields[1] == oid {
				found = true
			}
		}
		scanErr := scanner.Err()
		pr.Close()
		cmdErr := <-cmdErrCh
		if cmdErr != nil {
			return false, cmdErr
		}
		if scanErr != nil {
			return false, scanErr
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

func writeLocalLooseBlob(common, oid string, src *os.File) error {
	digest, err := archiveBlobHasher(oid)
	if err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	st, err := src.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() < 0 {
		return archiveBindingError()
	}
	objects, err := openArchiveDir(filepath.Join(common, "objects"))
	if err != nil {
		return err
	}
	defer objects.Close()
	if err := unix.Mkdirat(int(objects.Fd()), oid[:2], 0755); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	shardFD, err := unix.Openat(int(objects.Fd()), oid[:2], unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	shard := os.NewFile(uintptr(shardFD), oid[:2])
	defer shard.Close()
	tmpName := ".tmp-ato-obj-" + rand.Text()
	tmpFD, err := unix.Openat(shardFD, tmpName, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0444)
	if err != nil {
		return err
	}
	defer func() {
		if tmpName != "" {
			unix.Unlinkat(shardFD, tmpName, 0)
		}
	}()
	tmp := os.NewFile(uintptr(tmpFD), tmpName)
	zw := zlib.NewWriter(tmp)
	header := fmt.Sprintf("blob %d\x00", st.Size())
	_, err = io.WriteString(io.MultiWriter(zw, digest), header)
	var copied int64
	if err == nil {
		copied, err = io.Copy(io.MultiWriter(zw, digest), io.LimitReader(src, st.Size()+1))
	}
	if closeErr := zw.Close(); err == nil {
		err = closeErr
	}
	if err == nil && (copied != st.Size() || fmt.Sprintf("%x", digest.Sum(nil)) != oid) {
		err = archiveBindingError()
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := renameArchive(shardFD, tmpName, shardFD, oid[2:]); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return err
		}
		// Another writer materialized the same content-addressed loose object.
		if found, syncErr := syncLooseArchiveBlob(common, oid); syncErr != nil || !found {
			if syncErr != nil {
				return syncErr
			}
			return archiveBindingError()
		}
		return nil
	}
	tmpName = ""
	if err := shard.Sync(); err != nil {
		return err
	}
	return objects.Sync()
}

// hash-object -w skips writing when an alternate object store already has the
// blob. Materialize a local loose object before deleting our recovery copy so
// pruning or detaching the alternate cannot orphan the restored index.
func ensureLocalArchiveBlob(ctx context.Context, root, common string, src *os.File, oid string) error {
	alt, err := hasObjectAlternates(common)
	if err != nil || !alt {
		return err
	}
	found, err := syncLooseArchiveBlob(common, oid)
	if err != nil || found {
		return err
	}
	inPack, err := blobInLocalPack(ctx, root, common, oid)
	if err != nil || inPack {
		return err
	}
	return writeLocalLooseBlob(common, oid, src)
}

type archiveBlobDigest struct {
	hash.Hash
	remaining int64
}

func (d *archiveBlobDigest) Write(data []byte) (int, error) {
	if int64(len(data)) > d.remaining {
		return 0, archiveBindingError()
	}
	n, err := d.Hash.Write(data)
	d.remaining -= int64(n)
	return n, err
}

func verifyStoredArchiveBlob(ctx context.Context, root, common, oid string) error {
	digest, err := archiveBlobHasher(oid)
	if err != nil {
		return err
	}
	raw, _, err := gitLimit(ctx, root, nil, nil, 32, "cat-file", "-s", oid)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return archiveBindingError()
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || size < 0 {
		return archiveBindingError()
	}
	fmt.Fprintf(digest, "blob %d\x00", size)
	// Hash fixed-size chunks as Git streams the payload. hash-object --stdin
	// would buffer a pipe's entire contents to determine the blob size.
	stream := archiveBlobDigest{Hash: digest, remaining: size}
	if err := archiveBlobGit(ctx, root, nil, &stream, "cat-file", "blob", oid); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return archiveBindingError()
	}
	if stream.remaining != 0 || fmt.Sprintf("%x", digest.Sum(nil)) != oid {
		return archiveBindingError()
	}
	found, err := syncLooseArchiveBlob(common, oid)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	alt, err := hasObjectAlternates(common)
	if err != nil {
		return err
	}
	if !alt {
		return nil
	}
	inPack, err := blobInLocalPack(ctx, root, common, oid)
	if err != nil {
		return err
	}
	if !inPack {
		return archiveBindingError()
	}
	return nil
}

func removeArchiveBlobs(admin *os.File, archive string, restored map[string]ports.FileIdentity) error {
	blobs, err := openArchiveBlobs(admin)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return archiveBindingError()
	}
	defer blobs.Close()
	dir, err := dirID(blobs, false)
	if err != nil {
		return archiveIOError()
	}
	names, err := blobs.Readdirnames(-1)
	if err != nil {
		return archiveIOError()
	}
	fd := int(blobs.Fd())
	deletions := make(map[string]ports.FileIdentity, len(names))
	// Check every entry before deleting any copies. An unrelated file should
	// leave the recovery data in place for the operator to inspect.
	for _, name := range names {
		var st unix.Stat_t
		err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			return archiveBindingError()
		}
		id := ports.FileIdentity{Device: uint64(st.Dev), Inode: st.Ino}
		if expected, ok := restored[name]; ok {
			if id != expected {
				return archiveBindingError()
			}
		} else {
			// Interrupted archive writes use this intent's random name. A
			// clean frozen index never creates any blob temporary files.
			suffix, scoped := strings.CutPrefix(name, archiveBlobTempPrefix+archive+"-")
			if restored == nil || !scoped || !archiveName.MatchString(suffix) || int(st.Uid) != os.Geteuid() || st.Mode&0077 != 0 {
				return archiveBindingError()
			}
		}
		deletions[name] = id
	}
	for name, expected := range deletions {
		var st unix.Stat_t
		err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil || (ports.FileIdentity{Device: uint64(st.Dev), Inode: st.Ino}) != expected {
			return archiveBindingError()
		}
		if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return archiveIOError()
		}
	}
	actual, err := entryID(admin, archiveBlobsDir)
	if err != nil {
		return err
	}
	if actual == (ports.FileIdentity{}) {
		return nil
	}
	if actual != dir {
		return archiveBindingError()
	}
	if err := unix.Unlinkat(int(admin.Fd()), archiveBlobsDir, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return archiveIOError()
	}
	return nil
}
