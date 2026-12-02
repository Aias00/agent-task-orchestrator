//go:build darwin && cgo

package platform

/*
#include <sys/types.h>
#include <sys/sysctl.h>

static int ato_procargs(int pid, void *out, size_t *length) {
	int name[] = {CTL_KERN, KERN_PROCARGS2, pid};
	return sysctl(name, 3, out, length, NULL, 0);
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"path/filepath"

	"unsafe"
)

func processArguments(pid int) ([]string, error) {
	// Use kernel arguments and ignore the trailing environment.
	raw := make([]byte, 32<<10)
	n := C.size_t(len(raw))
	if C.ato_procargs(C.int(pid), unsafe.Pointer(&raw[0]), &n) != 0 || n > C.size_t(len(raw)) || n < 5 {
		return nil, ErrProcessUnknown
	}
	raw = raw[:int(n)]
	argc := int(binary.NativeEndian.Uint32(raw[:4]))
	if argc < 1 || argc > 256 {
		return nil, ErrProcessUnknown
	}
	pathEnd := bytes.IndexByte(raw[4:], 0)
	if pathEnd < 0 {
		return nil, ErrProcessUnknown
	}
	executable := string(raw[4 : 4+pathEnd])
	if filepath.Base(executable) != "go" {
		return nil, nil
	}
	raw = bytes.TrimLeft(raw[4+pathEnd+1:], "\x00")
	argv := make([]string, 0, argc)
	for range argc {
		arg, next, ok := bytes.Cut(raw, []byte{0})
		if !ok {
			return nil, ErrProcessUnknown
		}
		argv = append(argv, string(arg))
		raw = next
	}
	argv[0] = executable
	return argv, nil
}
