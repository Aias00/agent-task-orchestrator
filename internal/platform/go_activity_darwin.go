//go:build darwin && cgo

package platform

/*
#include <errno.h>
#include <libproc.h>
#include <sys/proc_info.h>
#include <sys/sysctl.h>

static int ato_activity_children(int pid, int *pids, int capacity) {
 errno = 0;
 int size = proc_listpids(PROC_PPID_ONLY, pid, pids, capacity);
 if (size > 0 || errno == 0) return size;
 return -errno;
}

static int ato_activity_argmax(void) {
 int mib[] = {CTL_KERN, KERN_ARGMAX};
 int argmax = 0;
 size_t size = sizeof(argmax);
 if (sysctl(mib, 2, &argmax, &size, NULL, 0) != 0) return 0;
 return argmax;
}

static int ato_activity_args(int pid, void *raw, size_t *size) {
 int mib[] = {CTL_KERN, KERN_PROCARGS2, pid};
 return sysctl(mib, 3, raw, size, NULL, 0);
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"syscall"
	"unsafe"
)

func activityChildren(ctx context.Context, root int) (map[int][]int, bool) {
	children := make(map[int][]int)
	pending := []int{root}
	seen := map[int]bool{root: true}
	var pids [activityProcessLimit]C.int
	complete := true
	for len(pending) > 0 {
		if ctx.Err() != nil {
			return children, false
		}
		pid := pending[0]
		pending = pending[1:]
		size := int(C.ato_activity_children(C.int(pid), &pids[0], C.int(unsafe.Sizeof(pids))))
		width := int(unsafe.Sizeof(pids[0]))
		n := size / width
		if size < 0 || size%width != 0 || n >= len(pids) {
			complete = false
		}
		for _, child := range pids[:max(0, min(n, len(pids)))] {
			if child <= 1 || seen[int(child)] {
				continue
			}
			if len(seen) >= activityProcessLimit {
				return children, false
			}
			seen[int(child)] = true
			children[pid] = append(children[pid], int(child))
			pending = append(pending, int(child))
		}
	}
	return children, complete
}

func activityGoCommand(pid int) ([]string, string, error) {
	var exe [C.PROC_PIDPATHINFO_MAXSIZE]C.char
	if C.proc_pidpath(C.int(pid), unsafe.Pointer(&exe[0]), C.uint(unsafe.Sizeof(exe))) <= 0 {
		return nil, "", ErrProcessUnknown
	}
	image := C.GoString(&exe[0])
	if filepath.Base(image) != "go" {
		return nil, "", nil
	}
	args, err := processArguments(pid)
	if err != nil {
		return nil, "", err
	}
	if !isGoTest(args) {
		return nil, "", nil
	}
	if trusted, err := isGoToolchain(image); !trusted {
		return nil, "", err
	}
	var paths C.struct_proc_vnodepathinfo
	if C.proc_pidinfo(C.int(pid), C.PROC_PIDVNODEPATHINFO, 0, unsafe.Pointer(&paths), C.int(unsafe.Sizeof(paths))) != C.int(unsafe.Sizeof(paths)) {
		// Group sampling can use the verified argv even if cwd is unavailable.
		return args, "", nil
	}
	return args, C.GoString(&paths.pvi_cdir.vip_path[0]), nil
}

func processArguments(pid int) ([]string, error) {
	const limit = 2 << 20
	// The kernel copies the environment along with argv. Size for both even
	// though the parser only uses argv, and retry if the buffer is too small.
	capacity := min(limit, max(64<<10, int(C.ato_activity_argmax())))
	for {
		raw := make([]byte, capacity)
		length := C.size_t(len(raw))
		status, err := C.ato_activity_args(C.int(pid), unsafe.Pointer(&raw[0]), &length)
		if status == 0 {
			if length > C.size_t(len(raw)) {
				return nil, ErrProcessUnknown
			}
			return parseDarwinArguments(raw[:length])
		}
		if err != syscall.ENOMEM || capacity == limit {
			return nil, errors.Join(ErrProcessUnknown, err)
		}
		capacity = min(limit, capacity*2)
	}
}

func parseDarwinArguments(raw []byte) ([]string, error) {
	if len(raw) <= 4 {
		return nil, ErrProcessUnknown
	}
	argc := int(binary.NativeEndian.Uint32(raw[:4]))
	_, remaining, ok := bytes.Cut(raw[4:], []byte{0}) // skip the original executable path
	if !ok || argc < 1 || argc > 1024 {
		return nil, ErrProcessUnknown
	}
	remaining = bytes.TrimLeft(remaining, "\x00")
	args := make([]string, 0, argc)
	for range argc {
		var value []byte
		value, remaining, ok = bytes.Cut(remaining, []byte{0})
		if !ok {
			return nil, ErrProcessUnknown
		}
		args = append(args, string(value))
	}
	return args, nil
}
