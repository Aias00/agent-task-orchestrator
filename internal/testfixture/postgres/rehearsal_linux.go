package postgresfixture

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func linuxInventory(_ context.Context) (map[int]ipcSegment, error) {
	data, err := os.ReadFile("/proc/sysvipc/shm")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	header := strings.Fields(lines[0])
	cols := map[string]int{}
	for i, key := range header {
		cols[key] = i
	}
	for _, key := range []string{"shmid", "key", "cpid", "uid", "nattch"} {
		if _, ok := cols[key]; !ok {
			return nil, fmt.Errorf("missing IPC column %s", key)
		}
	}
	rows := map[int]ipcSegment{}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) != len(header) {
			return nil, fmt.Errorf("invalid /proc/sysvipc/shm row")
		}
		nums := map[string]int{}
		for _, k := range []string{"shmid", "key", "cpid", "nattch"} {
			n, err := strconv.Atoi(fields[cols[k]])
			if err != nil {
				return nil, err
			}
			nums[k] = n
		}
		rows[nums["shmid"]] = ipcSegment{ipcIdentity: ipcIdentity{key: uint32(nums["key"]), creator: nums["cpid"]}, owner: fields[cols["uid"]], attachments: nums["nattch"]}
	}
	return rows, nil
}
func beginRehearsal(ctx context.Context, data string) (*ipcCleanup, error) {
	ops := ipcOperations{inventory: linuxInventory, owner: strconv.Itoa(os.Getuid()),
		inodeKey: func(p string) (uint32, error) {
			var st unix.Stat_t
			err := unix.Stat(p, &st)
			return uint32(st.Ino), err
		},
		creatorGone: func(pid int) bool { return errors.Is(unix.Kill(pid, 0), unix.ESRCH) },
		remove: func(ctx context.Context, id int) error {
			return exec.CommandContext(ctx, "/usr/bin/ipcrm", "-m", strconv.Itoa(id)).Run()
		}}
	return beginIPC(ctx, data, ops, math.MaxUint32)
}
