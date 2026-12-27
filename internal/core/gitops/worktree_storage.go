package gitops

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// WorktreeStorage is the identity of an explicitly initialized local storage root.
type WorktreeStorage struct {
	Root string `json:"root"`
	ID   string `json:"id"`
}

// LocalWorktreeStorage keeps checkout reservations in the instance state even
// when the selected worktree filesystem is unavailable.
type LocalWorktreeStorage struct {
	StateRoot string
	Current   func() (WorktreeStorage, error)
}

const storageMarker = ".ato-worktree-storage"

func storageLockReason(storage WorktreeStorage) string {
	return "ATO worktree storage " + storage.ID
}

func (r *Repository) matchesStorageLock(wt ports.Worktree, reason string) bool {
	if r == nil || r.LocalStorage == nil || !strings.HasPrefix(reason, "ATO worktree storage ") {
		return false
	}
	expected, storage, err := r.expectedWorktree(wt.Task, wt.Base)
	return err == nil && storage.Root != "" && wt.Path == expected.Path && reason == storageLockReason(storage)
}

// Git must keep the linked metadata while its checkout volume is disconnected.
// Operators' own locks still prevent cleanup.
func (r *Repository) storageOwnsLock(wt ports.Worktree, gitdir string) bool {
	if r.LocalStorage == nil || filepath.Dir(wt.Path) == r.WorktreesDir {
		return false
	}
	admin, err := openArchiveDir(gitdir)
	if err != nil {
		return false
	}
	defer admin.Close()
	reason, err := archiveText(admin, "locked")
	return err == nil && r.matchesStorageLock(wt, reason)
}

type checkoutPlacement struct {
	Storage  WorktreeStorage `json:"storage"`
	Repo     ports.RepoKey   `json:"repo_key"`
	RepoRoot string          `json:"repo_root"`
}

func storageUnavailable() error {
	return failure(ports.ErrWorktreeStorageUnavailable, "Configured worktree storage is unavailable. Reconnect the filesystem or inspect its directory and identity.")
}

func storagePath(path, state string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0) &&
		!platform.PathWithin(state, path) && !platform.PathWithin(path, state)
}

// Compare directory identities as well as names. Case-insensitive filesystems
// can expose an existing state or repository directory under a second spelling.
func storageInside(path, root string) bool {
	if platform.PathWithin(path, root) {
		return true
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false
	}
	for dir := path; dir != "/"; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, rootInfo) {
			return true
		}
	}
	return false
}

// Initialize creates only the selected leaf under an existing canonical parent.
// On macOS a /Volumes path must be on a mounted volume even during explicit setup.
func (s LocalWorktreeStorage) Initialize(path string) (WorktreeStorage, error) {
	var target WorktreeStorage
	if !storagePath(path, s.StateRoot) || storageInside(path, s.StateRoot) || storageInside(s.StateRoot, path) || s.Contains(path) {
		return target, failure(ports.ErrInvalidServerConfig, "Worktree storage requires a normalized absolute path outside the instance state directory.")
	}
	parent, err := openArchiveDir(filepath.Dir(path))
	if err != nil {
		return target, storageUnavailable()
	}
	defer parent.Close()
	name := filepath.Base(path)
	if !isVolumeRoot(path) {
		if !onMountedVolume(path, parent) {
			return target, storageUnavailable()
		}
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return target, storageUnavailable()
		}
	}
	root, err := openStorageChild(parent, name)
	if err != nil {
		return target, storageUnavailable()
	}
	defer root.Close()
	rootID, err := dirID(root, true)
	if err != nil || !onMountedVolume(path, root) {
		return target, storageUnavailable()
	}
	id, err := s.marker(root)
	if errors.Is(err, os.ErrNotExist) {
		if _, err := root.Readdirnames(1); !errors.Is(err, io.EOF) {
			return target, failure(ports.ErrBindingChanged, "Worktree storage directory must be empty on first setup.")
		}
		id = rand.Text()
		if err := writeNewStorageFile(root, storageMarker, []byte(s.StateRoot+"\n"+id)); err != nil {
			return target, storageUnavailable()
		}
	} else if err != nil {
		return target, storageUnavailable()
	}
	target = WorktreeStorage{Root: path, ID: id}
	for _, name := range []string{"worktrees", "worktree-archives"} {
		if err := unix.Mkdirat(int(root.Fd()), name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return target, storageUnavailable()
		}
		child, err := privateStorageChild(root, name, rootID.Device)
		if err != nil {
			return target, storageUnavailable()
		}
		child.Close()
	}
	if errors.Join(root.Sync(), parent.Sync()) != nil {
		return target, storageUnavailable()
	}
	return target, s.Status(target)
}

func storageVolume(path string) string {
	top, suffix, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if runtime.GOOS != "darwin" || !strings.EqualFold(top, "Volumes") {
		return ""
	}
	volume, _, _ := strings.Cut(suffix, "/")
	return filepath.Join("/Volumes", volume)
}

func isVolumeRoot(path string) bool {
	return strings.EqualFold(path, storageVolume(path))
}

// Check both the named mount and the opened directory. A descriptor opened on
// a shadow directory can survive a later mount.
func onMountedVolume(path string, dir *os.File) bool {
	volume := storageVolume(path)
	if volume == "" {
		return true
	}
	if volume == "/Volumes" {
		return false
	}
	var mounted, volumes unix.Stat_t
	if unix.Lstat(volume, &mounted) != nil || unix.Stat("/Volumes", &volumes) != nil ||
		mounted.Mode&unix.S_IFMT != unix.S_IFDIR || mounted.Dev == volumes.Dev {
		return false
	}
	id, err := dirID(dir, false)
	return err == nil && id.Device != uint64(volumes.Dev)
}

func (s LocalWorktreeStorage) marker(root *os.File) (string, error) {
	raw, err := readStorageFile(root, storageMarker)
	if err != nil {
		return "", err
	}
	id, ok := strings.CutPrefix(string(raw), s.StateRoot+"\n")
	if !ok || !archiveName.MatchString(id) {
		return "", storageUnavailable()
	}
	return id, nil
}

func (s LocalWorktreeStorage) available(target WorktreeStorage, name string) error {
	f, err := s.openStorageDir(target, name)
	if err != nil {
		return err
	}
	return f.Close()
}

func (s LocalWorktreeStorage) openStorageDir(target WorktreeStorage, name string) (*os.File, error) {
	if !storagePath(target.Root, s.StateRoot) || !archiveName.MatchString(target.ID) {
		return nil, storageUnavailable()
	}
	root, err := openArchiveDir(target.Root)
	if err != nil {
		return nil, storageUnavailable()
	}
	defer root.Close()
	rootID, err := dirID(root, true)
	if err != nil || !onMountedVolume(target.Root, root) {
		return nil, storageUnavailable()
	}
	id, err := s.marker(root)
	if err != nil || id != target.ID {
		return nil, storageUnavailable()
	}
	return privateStorageChild(root, name, rootID.Device)
}

func openStorageChild(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, storageUnavailable()
	}
	return os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name)), nil
}

func privateStorageChild(root *os.File, name string, device uint64) (*os.File, error) {
	child, err := openStorageChild(root, name)
	if err != nil {
		return nil, err
	}
	childID, err := dirID(child, true)
	if err != nil || childID.Device != device {
		child.Close()
		return nil, storageUnavailable()
	}
	return child, nil
}

func (s LocalWorktreeStorage) Status(target WorktreeStorage) error {
	if err := s.available(target, "worktrees"); err != nil {
		return err
	}
	return s.available(target, "worktree-archives")
}

func (s LocalWorktreeStorage) placementPath(task ports.TaskBinding) string {
	return filepath.Join(s.StateRoot, "worktree-placements", string(taskID(task))+".json")
}

func (s LocalWorktreeStorage) placement(task ports.TaskBinding) (checkoutPlacement, bool, error) {
	var p checkoutPlacement
	path := s.placementPath(task)
	dir, err := openArchiveDir(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, failure(ports.ErrBindingChanged, "checkout placement directory changed")
	}
	defer dir.Close()
	if _, err := dirID(dir, true); err != nil {
		return p, false, failure(ports.ErrBindingChanged, "checkout placement directory is not private")
	}
	raw, err := readStorageFile(dir, filepath.Base(path))
	if errors.Is(err, os.ErrNotExist) {
		return p, false, nil
	}
	if err != nil || json.Unmarshal(raw, &p) != nil || p.Repo != task.Repository.Key || p.RepoRoot != task.Repository.Root ||
		(p.Storage != (WorktreeStorage{}) && (!storagePath(p.Storage.Root, s.StateRoot) || !archiveName.MatchString(p.Storage.ID))) {
		return p, false, failure(ports.ErrBindingChanged, "checkout placement record changed")
	}
	return p, true, nil
}

func (s LocalWorktreeStorage) reserve(task ports.TaskBinding, legacyPath string) (WorktreeStorage, error) {
	p, ok, err := s.placement(task)
	if err != nil || ok {
		return p.Storage, err
	}
	_, err = os.Lstat(legacyPath)
	if errors.Is(err, os.ErrNotExist) {
		p.Storage, err = s.Current()
		if err == nil && p.Storage != (WorktreeStorage{}) {
			if storageInside(p.Storage.Root, task.Repository.Root) || storageInside(task.Repository.Root, p.Storage.Root) ||
				storageInside(p.Storage.Root, string(task.Repository.Key)) || storageInside(string(task.Repository.Key), p.Storage.Root) {
				return WorktreeStorage{}, failure(ports.ErrBindingChanged, "worktree storage overlaps the Git repository")
			}
			err = s.available(p.Storage, "worktrees")
		}
	}
	if err != nil {
		return WorktreeStorage{}, err
	}
	p.Repo, p.RepoRoot = task.Repository.Key, task.Repository.Root
	path := s.placementPath(task)
	if err := privateDir(filepath.Dir(path)); err != nil {
		return WorktreeStorage{}, err
	}
	dir, err := openArchiveDir(filepath.Dir(path))
	if err != nil {
		return WorktreeStorage{}, err
	}
	defer dir.Close()
	if _, err := dirID(dir, true); err != nil {
		return WorktreeStorage{}, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return WorktreeStorage{}, err
	}
	if err := writeNewStorageFile(dir, filepath.Base(path), raw); errors.Is(err, os.ErrExist) {
		p, ok, err = s.placement(task)
		if err == nil && !ok {
			err = failure(ports.ErrBindingChanged, "checkout placement reservation disappeared")
		}
		return p.Storage, err
	} else if err != nil {
		return WorktreeStorage{}, err
	}
	return p.Storage, nil
}

// Contains identifies a configured storage tree even after the instance changes
// its active root. Inputs from executable lookup are canonical absolute paths.
func (s LocalWorktreeStorage) Contains(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for dir := filepath.Dir(path); dir != "/"; dir = filepath.Dir(dir) {
		root, err := openArchiveDir(dir)
		if err != nil {
			continue
		}
		_, err = s.marker(root)
		root.Close()
		if err == nil {
			return true
		}
	}
	return false
}

func readStorageFile(dir *os.File, name string) ([]byte, error) {
	f, err := archiveFile(dir, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	const maxSize = 64 << 10
	if int(st.Uid) != os.Geteuid() || st.Mode&0077 != 0 || st.Nlink != 1 || st.Size > maxSize {
		return nil, storageUnavailable()
	}
	return io.ReadAll(io.LimitReader(f, maxSize+1))
}

func writeNewStorageFile(dir *os.File, name string, data []byte) error {
	fd := int(dir.Fd())
	tmp := ".placement-" + rand.Text()
	newfd, err := unix.Openat(fd, tmp, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(fd, tmp, 0)
	f := os.NewFile(uintptr(newfd), tmp)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	// Publish only complete data and let the first reservation win.
	if err := renameArchive(fd, tmp, fd, name); err != nil {
		return err
	}
	return dir.Sync()
}
