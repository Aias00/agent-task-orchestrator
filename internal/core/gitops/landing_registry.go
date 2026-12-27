package gitops

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const landingRegistryMarker = ".ato-landing-mode"
const registryWriteBits = 0222

func registryConflict() error {
	return failure(ports.ErrHostGitConflict, "linked worktree registration could not be fenced")
}

// Worktree add creates an admin directory before initializing its HEAD and
// index. It does not take an advisory lock on the registry. Suspend directory
// writes through the CAS so a new Git checkout cannot escape the HEAD and
// index locks taken for the registrations already present.
func withLandingRegistry(common string, run func(*os.File) error) (err error) {
	path := filepath.Join(common, "worktrees")
	if err := os.Mkdir(path, 0777); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dir, err := lockLandingRegistry(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := restoreLandingRegistry(dir); err != nil {
		return err
	}
	fd := int(dir.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&0200 == 0 {
		return registryConflict()
	}
	mode := uint32(st.Mode) & 07777
	if err := saveLandingRegistryMode(dir, mode); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, restoreLandingRegistry(dir)) }()
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := unix.Fchmod(fd, mode&^registryWriteBits); err != nil {
		return err
	}
	// Verify the filesystem enforces the fence for ordinary Git processes
	// running with this identity, including when ACLs override mode bits.
	if err := unix.Faccessat(fd, ".", unix.W_OK, unix.AT_EACCESS); !errors.Is(err, unix.EACCES) {
		return registryConflict()
	}
	return run(dir)
}

func saveLandingRegistryMode(dir *os.File, mode uint32) error {
	fd := int(dir.Fd())
	name := ".ato-landing-mode-" + rand.Text()
	n, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(fd, name, 0)
	file := os.NewFile(uintptr(n), name)
	if _, err = file.WriteString(strconv.FormatUint(uint64(mode), 8)); err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return unix.Renameat(fd, name, fd, landingRegistryMarker)
}

func lockLandingRegistry(path string) (*os.File, error) {
	dir, err := openArchiveDir(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		dir.Close()
		return nil, registryConflict()
	}
	return dir, nil
}

func recoverLandingRegistry(common string) error {
	path := filepath.Join(common, "worktrees")
	if _, err := os.Lstat(filepath.Join(path, landingRegistryMarker)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	dir, err := lockLandingRegistry(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return restoreLandingRegistry(dir)
}

func restoreLandingRegistry(dir *os.File) error {
	fd := int(dir.Fd())
	data, err := readRegularAt(fd, landingRegistryMarker, 4)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	mode, err := strconv.ParseUint(string(data), 8, 12)
	var st unix.Stat_t
	if err != nil || mode&0200 == 0 || unix.Fstat(fd, &st) != nil || int(st.Uid) != os.Geteuid() {
		return registryConflict()
	}
	current := uint64(st.Mode) & 07777
	if current != mode && current != mode&^registryWriteBits {
		return registryConflict()
	}
	if err := unix.Fchmod(fd, uint32(mode)); err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		return err
	}
	return unix.Unlinkat(fd, landingRegistryMarker, 0)
}

func checkLandingRegistry(registry *os.File, registrations map[string]struct{}) error {
	fd, err := unix.Openat(int(registry.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), registry.Name())
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	// Git can omit a registration whose HEAD or backlink is still being
	// initialized. The fenced registry must account for every admin directory.
	listed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			if _, ok := registrations[entry.Name()]; !ok {
				return registryConflict()
			}
			listed++
		} else if entry.Type()&os.ModeSymlink != 0 {
			return registryConflict()
		}
	}
	if len(registrations) != listed {
		return registryConflict()
	}
	return nil
}

type landingPath struct {
	root    string
	offline bool
}

type linkedLandingCheckout struct {
	path        landingPath
	root, admin *os.File
}

func (w linkedLandingCheckout) close() {
	if w.root != nil {
		w.root.Close()
	}
	if w.admin != nil {
		w.admin.Close()
	}
}

func openLinkedLandingCheckout(path landingPath, registry *os.File) (w linkedLandingCheckout, err error) {
	invalid := failure(ports.ErrHostGitConflict, "a linked worktree registration no longer matches its checkout")
	w.path = path
	root := path.root
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	var admin string
	if path.offline {
		// Never skip a disconnected task's HEAD or index locks. Its
		// administration directory and its backlink still live in Git.
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) || !taskPattern.MatchString(filepath.Base(root)) {
			return w, invalid
		}
		admin = filepath.Join(registry.Name(), filepath.Base(root))
	} else {
		w.root, err = openArchiveDir(root)
		if err != nil {
			return w, invalid
		}
		gitfile, err := readRegularAt(int(w.root.Fd()), ".git", 1<<20)
		name, ok := strings.CutPrefix(string(gitfile), "gitdir: ")
		admin = linkedGitPath(root, name)
		if err != nil || !ok || filepath.Dir(admin) != registry.Name() {
			return w, invalid
		}
	}
	fd, err := unix.Openat(int(registry.Fd()), filepath.Base(admin), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return w, invalid
	}
	w.admin = os.NewFile(uintptr(fd), admin)
	backlink, err := readRegularAt(fd, "gitdir", 1<<20)
	if err != nil || linkedGitPath(admin, string(backlink)) != filepath.Join(root, ".git") {
		return w, invalid
	}
	binding, err := readRegularAt(fd, "commondir", 1<<20)
	if err != nil || linkedGitPath(admin, string(binding)) != filepath.Dir(registry.Name()) {
		return w, invalid
	}
	return w, nil
}

func linkedGitPath(dir, name string) string {
	name = strings.TrimRight(name, "\r\n")
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(dir, name)
}

func sameLandingDirectory(held *os.File, path string) bool {
	before, err := held.Stat()
	if err != nil {
		return false
	}
	now, err := os.Lstat(path)
	return err == nil && os.SameFile(before, now)
}

func sameLandingFiles(held, current *os.File) bool {
	before, err := held.Stat()
	if err != nil {
		return false
	}
	now, err := current.Stat()
	return err == nil && os.SameFile(before, now)
}

func (w linkedLandingCheckout) verify(registry *os.File) error {
	current, err := openLinkedLandingCheckout(w.path, registry)
	if err != nil {
		return err
	}
	defer current.close()
	if current.admin.Name() != w.admin.Name() ||
		!sameLandingFiles(w.admin, current.admin) || !w.path.offline && !sameLandingFiles(w.root, current.root) {
		return registryConflict()
	}
	return nil
}
