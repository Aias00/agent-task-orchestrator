package platform

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func processArguments(pid int) ([]string, error) {
	dir := fmt.Sprintf("/proc/%d", pid)
	executable, err := os.Readlink(dir + "/exe")
	if err != nil {
		return nil, err
	}
	if filepath.Base(executable) != "go" {
		return nil, nil
	}
	file, err := os.Open(dir + "/cmdline")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	const limit = 32 << 10
	raw, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil || len(raw) == limit || !bytes.HasSuffix(raw, []byte{0}) {
		return nil, ErrProcessUnknown
	}
	argv := strings.Split(string(raw[:len(raw)-1]), "\x00")
	argv[0] = executable
	return argv, nil
}
