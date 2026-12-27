package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// ListenUnix preserves the pathname lease and stale-socket signature used by
// the local HTTP listener. It holds the lock until Close removes its own inode.
func ListenUnix(ctx context.Context, path string) (net.Listener, error) {
	return listenUnix(ctx, path, 0660)
}

// ListenUnixOwnerOnly takes a pathname lease for the CLI's owner-only socket.
func ListenUnixOwnerOnly(ctx context.Context, path string) (net.Listener, error) {
	return listenUnix(ctx, path, 0600)
}

// ListenUnixService shares the socket with the configured parent directory's
// group when the directory grants group search permission.
func ListenUnixService(ctx context.Context, path string) (net.Listener, error) {
	return listenUnix(ctx, path, 0)
}

// ValidateUnixSocketPath checks the filesystem address before service bootstrap.
func ValidateUnixSocketPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || len(path) > 103 || strings.ContainsFunc(path, func(r rune) bool { return r < 32 || r == 127 }) {
		return &ports.APIError{Code: ports.ErrUsage, Message: "use an absolute normalized Unix socket path of at most 103 bytes"}
	}
	return nil
}

func listenUnix(ctx context.Context, path string, mode uint32) (net.Listener, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateUnixSocketPath(path); err != nil {
		return nil, err
	}
	parent, name := filepath.Dir(path), filepath.Base(path)
	dir, dirStat, err := socketDir(parent)
	if err != nil {
		return nil, socketError(err)
	}
	if mode == 0 {
		mode = 0600
		if dirStat.Mode&0010 != 0 {
			mode = 0660
		}
	}
	owned := false
	defer func() {
		if !owned {
			unix.Close(dir)
		}
	}()
	lockFD, err := unix.Openat(dir, name+".lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, socketError(err)
	}
	lock := os.NewFile(uintptr(lockFD), name+".lock")
	defer func() {
		if !owned {
			lock.Close()
		}
	}()
	var lockStat, entry unix.Stat_t
	if err = unix.Fstat(lockFD, &lockStat); err != nil {
		return nil, socketError(err)
	}
	if lockStat.Mode&unix.S_IFMT != unix.S_IFREG || lockStat.Mode&0077 != 0 || int(lockStat.Uid) != os.Geteuid() || lockStat.Nlink != 1 {
		return nil, socketError(unix.EPERM)
	}
	if err = unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, socketError(err)
	}
	if err = unix.Fstatat(dir, name+".lock", &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameSocketInode(lockStat, entry) {
		return nil, socketError(unix.EBUSY)
	}
	if !sameSocketDir(parent, dirStat) {
		return nil, socketError(unix.EBUSY)
	}
	if err = unix.Fstatat(dir, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if entry.Mode&unix.S_IFMT != unix.S_IFSOCK || entry.Uid != dirStat.Uid || entry.Nlink != 1 {
			return nil, socketError(unix.EPERM)
		}
		pin, err := io.ReadAll(io.LimitReader(lock, 129))
		if err != nil || string(pin) != socketSignature(entry) {
			return nil, socketError(unix.EBUSY)
		}
		dial := net.Dialer{Timeout: 200 * time.Millisecond}
		connected, err := dial.DialContext(ctx, "unix", path)
		if connected != nil {
			connected.Close()
		}
		if !errors.Is(err, unix.ECONNREFUSED) {
			return nil, socketError(unix.EBUSY)
		}
		var last unix.Stat_t
		if err = unix.Fstatat(dir, name, &last, unix.AT_SYMLINK_NOFOLLOW); err != nil || socketSignature(last) != socketSignature(entry) || !sameSocketDir(parent, dirStat) {
			return nil, socketError(unix.EBUSY)
		}
		if err = unix.Unlinkat(dir, name, 0); err != nil {
			return nil, socketError(err)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return nil, socketError(err)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, socketError(err)
	}
	listener.SetUnlinkOnClose(false)
	var bound unix.Stat_t
	witnessed := false
	defer func() {
		if !owned {
			listener.Close()
			if witnessed {
				_ = removeSocket(dir, name, bound)
			}
		}
	}()
	if err = unix.Fstatat(dir, name, &bound, unix.AT_SYMLINK_NOFOLLOW); err != nil || bound.Mode&unix.S_IFMT != unix.S_IFSOCK || bound.Uid != dirStat.Uid || bound.Nlink != 1 {
		return nil, socketError(unix.EBUSY)
	}
	witnessed = true
	if !sameSocketDir(parent, dirStat) {
		return nil, socketError(unix.EBUSY)
	}
	if mode&0060 != 0 && dirStat.Mode&0010 != 0 && bound.Gid != dirStat.Gid {
		return nil, socketError(unix.EPERM)
	}
	if err = unix.Fchmodat(dir, name, mode, 0); err != nil {
		return nil, socketError(err)
	}
	if err = unix.Fstatat(dir, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameSocketInode(entry, bound) {
		return nil, socketError(unix.EBUSY)
	}
	signature := socketSignature(entry)
	if _, err = lock.WriteAt([]byte(signature), 0); err != nil {
		return nil, socketError(err)
	}
	if err = lock.Truncate(int64(len(signature))); err != nil {
		return nil, socketError(err)
	}
	if err = lock.Sync(); err != nil {
		return nil, socketError(err)
	}
	owned = true
	return &unixListener{UnixListener: listener, dir: dir, name: name, lock: lock, bound: bound}, nil
}

type unixListener struct {
	*net.UnixListener
	dir      int
	name     string
	lock     *os.File
	bound    unix.Stat_t
	once     sync.Once
	closeErr error
}

func (s *unixListener) Close() error {
	s.once.Do(func() {
		s.closeErr = errors.Join(s.UnixListener.Close(), removeSocket(s.dir, s.name, s.bound), s.lock.Close(), unix.Close(s.dir))
	})
	return s.closeErr
}

func socketDir(path string) (int, unix.Stat_t, error) {
	flags := unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_RDONLY | unix.O_CLOEXEC
	var st unix.Stat_t
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, st, err
	}
	for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if name == "" {
			continue
		}
		next, err := unix.Openat(fd, name, flags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, st, err
		}
		fd = next
		if err = unix.Fstat(fd, &st); err != nil {
			unix.Close(fd)
			return -1, st, err
		}
		if st.Uid != 0 && int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 && st.Mode&unix.S_ISVTX == 0 {
			unix.Close(fd)
			return -1, st, unix.EPERM
		}
	}
	if err = unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, st, err
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&0700 != 0700 || st.Mode&0027 != 0 {
		unix.Close(fd)
		return -1, st, unix.EPERM
	}
	return fd, st, nil
}

func sameSocketInode(a, b unix.Stat_t) bool { return a.Dev == b.Dev && a.Ino == b.Ino }
func sameSocketDir(path string, expected unix.Stat_t) bool {
	var st unix.Stat_t
	return unix.Lstat(path, &st) == nil && sameSocketInode(st, expected)
}
func socketSignature(st unix.Stat_t) string {
	return fmt.Sprintf("%d %d %d\n", st.Dev, st.Ino, int64(st.Ctim.Sec)*1_000_000_000+int64(st.Ctim.Nsec))
}
func removeSocket(dir int, name string, bound unix.Stat_t) error {
	var now unix.Stat_t
	err := unix.Fstatat(dir, name, &now, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if sameSocketInode(bound, now) && now.Mode&unix.S_IFMT == unix.S_IFSOCK {
		return unix.Unlinkat(dir, name, 0)
	}
	return nil
}
func socketError(err error) error {
	if errors.Is(err, unix.EBUSY) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EADDRINUSE) {
		return &ports.APIError{Code: ports.ErrBusy, Message: "Unix socket path is occupied or its ownership changed"}
	}
	return &ports.APIError{Code: ports.ErrInvalidServerConfig, Message: "cannot securely prepare the Unix socket path and lock"}
}
