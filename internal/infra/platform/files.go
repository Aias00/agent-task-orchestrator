package platform

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// PathWithin reports lexical containment, including equality. Callers can
// resolve symlinks first when checking containment on the filesystem.
func PathWithin(path, root string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

var ErrPrivateDir = errors.New("expected an owner-only directory")

// EnsurePrivateDir creates the directory if requested and checks ownership,
// permissions and the final path component.
func EnsurePrivateDir(path string, create bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrPrivateDir
	}
	if create {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0077 != 0 || int(st.Uid) != os.Geteuid() {
		return ErrPrivateDir
	}
	return nil
}

func OpenNoFollow(path string) (*os.File, error) {
	return OpenNoFollowAt(unix.AT_FDCWD, path)
}

func OpenNoFollowAt(dir int, path string) (*os.File, error) {
	fd, err := unix.Openat(dir, path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func ReadRegularFile(path string, limit int64) ([]byte, error) {
	file, err := OpenNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ReadRegular(file, limit)
}

// ReadRegular reads at most limit bytes from an already opened regular file.
func ReadRegular(file *os.File, limit int64) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, os.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, os.ErrInvalid
	}
	return data, err
}

// WriteAtomicFile replaces a file after syncing its private temporary contents.
func WriteAtomicFile(path string, data []byte, syncDirectory bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".ato-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil || !syncDirectory {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
