package platform

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// Locks implements the shared Python/Go flock protocol on a stable inode.
type Locks struct{}

var _ ports.HostLocks = Locks{}

type lease struct {
	once sync.Once
	fd   int
	err  error
}

func (Locks) Acquire(ctx context.Context, path string, exclusive bool) (ports.FileLease, error) {
	return acquireLock(ctx, path, exclusive, true)
}

func (Locks) TryAcquire(ctx context.Context, path string, exclusive bool) (ports.FileLease, error) {
	return acquireLock(ctx, path, exclusive, false)
}

func acquireLock(ctx context.Context, path string, exclusive, wait bool) (ports.FileLease, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("lock path must be absolute")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err = unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
		unix.Close(fd)
		return nil, errors.Join(errors.New("lock path must be a regular file with one link"), err)
	}
	mode := unix.LOCK_SH
	if exclusive {
		mode = unix.LOCK_EX
	}
	for {
		err = unix.Flock(fd, mode|unix.LOCK_NB)
		if err == nil {
			var current unix.Stat_t
			if err = unix.Lstat(path, &current); err == nil && current.Dev == stat.Dev && current.Ino == stat.Ino && current.Nlink == 1 {
				if err = ctx.Err(); err == nil {
					return &lease{fd: fd}, nil
				}
			}
			unix.Close(fd)
			return nil, errors.Join(errors.New("lock path changed or acquisition was canceled"), err)
		}
		if !wait || !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			break
		}
		if err = pause(ctx, 25*time.Millisecond); err != nil {
			break
		}
	}
	unix.Close(fd)
	return nil, err
}

func (l *lease) Release() error {
	l.once.Do(func() { l.err = errors.Join(unix.Flock(l.fd, unix.LOCK_UN), unix.Close(l.fd)) })
	return l.err
}
