//go:build darwin && cgo

package postgresfixture

/*
#include <errno.h>
#include <unistd.h>

extern int sandbox_check(pid_t pid, const char *operation, int filter, ...);

static int check_sysv_shm(void) {
    // SANDBOX_FILTER_NONE (0) requires no variadic arguments.
    int result = sandbox_check(getpid(), "ipc-sysv-shm", 0);
    return result < 0 ? -(errno ? errno : EIO) : result;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"syscall"
)

func checkIPCSandbox() error {
	decision := int(C.check_sysv_shm())
	if decision < 0 {
		return fmt.Errorf("cannot query ipc-sysv-shm: %w", syscall.Errno(-decision))
	}
	if decision > 0 {
		return errors.New("macOS sandbox denies ipc-sysv-shm; initdb was not started")
	}
	return nil
}
