package platform

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// A knote coalesces NOTE_FORK into its returned flags. Register before the
// launch gate opens and read once after Wait so a short-lived child also counts.
// Darwin cannot follow the descendants of a fork with NOTE_TRACK.
func watchForks(pid int) func(bool) bool {
	syscall.ForkLock.RLock()
	fd, err := unix.Kqueue()
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil
	}
	change := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD,
		Fflags: unix.NOTE_FORK | unix.NOTE_EXIT}
	if _, err := unix.Kevent(fd, []unix.Kevent_t{change}, nil, nil); err != nil {
		_ = unix.Close(fd)
		return nil
	}
	return func(waited bool) bool {
		defer unix.Close(fd)
		if !waited {
			return false
		}
		var events [1]unix.Kevent_t
		n, err := unix.Kevent(fd, nil, events[:], &unix.Timespec{})
		event := events[0]
		return err == nil && n == 1 && event.Ident == uint64(pid) && event.Filter == unix.EVFILT_PROC &&
			event.Flags&unix.EV_ERROR == 0 && event.Fflags&(unix.NOTE_EXIT|unix.NOTE_FORK) == unix.NOTE_EXIT
	}
}
