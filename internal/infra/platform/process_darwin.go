//go:build darwin && cgo

package platform

/*
#include <errno.h>
#include <libproc.h>
#include <dlfcn.h>
#include <stdint.h>
#include <mach/message.h>
#include <sys/proc_info.h>

static int ato_pidinfo(int pid, struct proc_bsdinfo *out) {
 errno = 0;
 int size = proc_pidinfo(pid, PROC_PIDTBSDINFO, 1, out, sizeof(*out));
 if (size == sizeof(*out) && out->pbi_pid == pid && out->pbi_start_tvsec) return 0;
 return errno ? errno : EACCES;
}

// XNU flavor 18 returns both BSD birth fields and the kernel PID version
// in one observation. Keep the private layout confined to recovery signaling.
struct ato_versioned_bsd {
 struct proc_bsdinfo bsd;
 uint8_t uuid[16];
 uint64_t unique_id;
 uint64_t parent_unique_id;
 int32_t pid_version;
 int32_t parent_pid_version;
 uint64_t reserved[2];
};

_Static_assert(sizeof(struct ato_versioned_bsd) == sizeof(struct proc_bsdinfo) + 56,
    "unsupported libproc process version layout");

static int ato_versioned_pid(int pid, struct ato_versioned_bsd *out) {
 errno = 0;
 int size = proc_pidinfo(pid, 18, 1, out, sizeof(*out));
 if (size == sizeof(*out) && out->bsd.pbi_pid == pid && out->bsd.pbi_start_tvsec) return 0;
 return errno ? errno : EACCES;
}

static int ato_signal_versioned(int pid, int32_t version, int sig) {
 int (*signal_token)(audit_token_t *, int) =
     (int (*)(audit_token_t *, int))dlsym(RTLD_DEFAULT, "proc_signal_with_audittoken");
 if (signal_token == NULL) return ENOTSUP;
 audit_token_t target = {{0}};
 target.val[5] = (uint32_t)pid;
 target.val[7] = (uint32_t)version;
 return signal_token(&target, sig);
}

static int ato_grouplist(int pgid, int *pids, int size) {
 errno = 0;
 int found = proc_listpids(PROC_PGRP_ONLY, pgid, pids, size);
 if (found > 0 || errno == 0) return found;
 return -errno;
}
*/
import "C"

import (
	"context"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"

	"golang.org/x/sys/unix"
)

func (Inspector) ProcessGroups(ctx context.Context) (map[int]struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	groups := make(map[int]struct{})
	for _, row := range rows {
		groups[int(row.Eproc.Pgid)] = struct{}{}
	}
	return groups, ctx.Err()
}

func readProcess(pid int) (processInfo, error) {
	var row C.struct_proc_bsdinfo
	if status := C.ato_pidinfo(C.int(pid), &row); status != 0 {
		return processInfo{}, syscall.Errno(status)
	}
	return processInfo{pgid: int(row.pbi_pgid), parent: int(row.pbi_ppid), zombie: row.pbi_status == 5, stamp: fmt.Sprintf("%d:%d", row.pbi_start_tvsec, row.pbi_start_tvusec)}, nil
}

func groupCandidates(group int) ([]int, error) {
	for capacity := 256; capacity <= 1<<18; capacity *= 2 {
		pids := make([]C.int, capacity)
		width := int(unsafe.Sizeof(pids[0]))
		size := int(C.ato_grouplist(C.int(group), &pids[0], C.int(capacity*width)))
		if size < 0 {
			return nil, syscall.Errno(-size)
		}
		if size == 0 {
			return []int{}, nil
		}
		if size >= capacity*width {
			continue
		}
		if size%width != 0 {
			return nil, ErrProcessUnknown
		}
		ids := make([]int, 0, size/width)
		for _, pid := range pids[:size/width] {
			if pid > 0 {
				ids = append(ids, int(pid))
			}
		}
		if len(ids) == 0 {
			return nil, ErrProcessUnknown
		}
		return ids, nil
	}
	return nil, ErrProcessUnknown
}

func signalExact(id ports.ProcessIdentity, group int, sig unix.Signal) error {
	var row C.struct_ato_versioned_bsd
	if status := C.ato_versioned_pid(C.int(id.PID), &row); status != 0 {
		return syscall.Errno(status)
	}
	current := processInfo{pgid: int(row.bsd.pbi_pgid), zombie: row.bsd.pbi_status == 5, stamp: fmt.Sprintf("%d:%d", row.bsd.pbi_start_tvsec, row.bsd.pbi_start_tvusec)}
	if current.zombie || (group != 0 && current.pgid != group) || current.identity(id.PID) != id {
		return unix.ESRCH
	}
	if status := C.ato_signal_versioned(C.int(id.PID), row.pid_version, C.int(sig)); status != 0 {
		return syscall.Errno(status)
	}
	return nil
}
