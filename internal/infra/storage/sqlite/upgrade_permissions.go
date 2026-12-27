package sqlite

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"golang.org/x/sys/unix"
)

// TightenLedgerModes repairs group/other bits left by restore tools. Work only
// on single-link files owned by this user, through an owned directory handle.
func TightenLedgerModes(taskPath string) (int, error) {
	dir, err := unix.Open(filepath.Dir(taskPath), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(dir)
	var st unix.Stat_t
	if err := unix.Fstat(dir, &st); err != nil {
		return 0, err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
		return 0, record.Error(ports.ErrForbidden)
	}
	count := 0
	for _, p := range []string{taskPath, RequestPath(taskPath), ParentPath(taskPath), ProjectPath(taskPath)} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			fd, err := unix.Openat(dir, filepath.Base(p)+suffix, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if errors.Is(err, unix.ENOENT) {
				if suffix == "" {
					break
				}
				continue
			}
			if err != nil {
				return count, err
			}
			changed, err := tightenLedger(fd, suffix == "")
			unix.Close(fd)
			if err != nil {
				return count, err
			}
			if changed {
				count++
			}
		}
	}
	return count, nil
}

func tightenLedger(fd int, database bool) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) {
		return false, record.Error(ports.ErrForbidden)
	}
	if database {
		var header [16]byte
		n, err := unix.Pread(fd, header[:], 0)
		if err != nil || n != len(header) || string(header[:]) != "SQLite format 3\x00" {
			return false, record.Error(ports.ErrStateCorrupt)
		}
	}
	if st.Mode&0077 == 0 {
		return false, nil
	}
	return true, unix.Fchmod(fd, uint32(st.Mode)&0700)
}
