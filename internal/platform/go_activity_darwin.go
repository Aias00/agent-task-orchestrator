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

static int ato_activity_args(int pid, char *raw, size_t *size) {
 int mib[] = {CTL_KERN, KERN_PROCARGS2, pid};
 return sysctl(mib, 3, raw, size, NULL, 0);
}
*/
import "C"

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/binary"
	"path/filepath"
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
	var raw [activityArgLimit]byte
	length := C.size_t(len(raw))
	if C.ato_activity_args(C.int(pid), (*C.char)(unsafe.Pointer(&raw[0])), &length) != 0 || length <= 4 || length > C.size_t(len(raw)) {
		return nil, "", ErrProcessUnknown
	}
	argc := int(binary.NativeEndian.Uint32(raw[:4]))
	_, remaining, ok := bytes.Cut(raw[4:length], []byte{0}) // skip the original executable path
	if !ok || argc < 2 || argc > 1024 {
		return nil, "", ErrProcessUnknown
	}
	remaining = bytes.TrimLeft(remaining, "\x00")
	args := make([]string, 0, argc)
	for range argc {
		var value []byte
		value, remaining, ok = bytes.Cut(remaining, []byte{0})
		if !ok {
			return nil, "", ErrProcessUnknown
		}
		args = append(args, string(value))
	}
	if !isGoTest(args) {
		return args, "", nil
	}
	info, err := buildinfo.ReadFile(image)
	if err != nil || info.Path != "cmd/go" {
		return nil, "", ErrProcessUnknown
	}
	var paths C.struct_proc_vnodepathinfo
	if C.proc_pidinfo(C.int(pid), C.PROC_PIDVNODEPATHINFO, 0, unsafe.Pointer(&paths), C.int(unsafe.Sizeof(paths))) != C.int(unsafe.Sizeof(paths)) {
		return nil, "", ErrProcessUnknown
	}
	return args, C.GoString(&paths.pvi_cdir.vip_path[0]), nil
}
