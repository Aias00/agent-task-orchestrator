package platform

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func activityChildren(ctx context.Context, _ int) (map[int][]int, bool) {
	// Read only kernel process topology. A user log, environment or argv
	// outside the bound tree is never used.
	const maxEntries = 8192
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, false
	}
	defer dir.Close()
	names, err := dir.Readdirnames(maxEntries + 1)
	complete := (err == nil || err == io.EOF) && len(names) <= maxEntries
	children := make(map[int][]int)
	for _, name := range names[:min(len(names), maxEntries)] {
		if ctx.Err() != nil {
			return children, false
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 1 {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", name, "stat"))
		if err != nil {
			complete = complete && missing(err)
			continue
		}
		info, err := parseLinuxStat(string(raw))
		if err != nil {
			complete = false
			continue
		}
		if !info.zombie {
			children[info.parent] = append(children[info.parent], pid)
		}
	}
	return children, complete
}

func activityGoCommand(pid int) ([]string, string, error) {
	root := fmt.Sprintf("/proc/%d/", pid)
	exe, err := os.Readlink(root + "exe")
	if err != nil || filepath.Base(exe) != "go" {
		return nil, "", err
	}
	args, err := processArguments(pid)
	if err != nil {
		return nil, "", err
	}
	if !isGoTest(args) {
		return nil, "", nil
	}
	if trusted, err := isGoToolchain(root + "exe"); !trusted {
		return nil, "", err
	}
	return args, root + "cwd", nil
}

func processArguments(pid int) ([]string, error) {
	const limit = 64 << 10
	cmd, err := os.Open(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	defer cmd.Close()
	raw, err := io.ReadAll(io.LimitReader(cmd, limit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > limit || raw[len(raw)-1] != 0 {
		return nil, ErrProcessUnknown
	}
	return strings.Split(string(raw[:len(raw)-1]), "\x00"), nil
}
