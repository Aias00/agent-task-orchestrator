package platform

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

func parseLinuxStat(raw string) (processInfo, error) {
	end := strings.LastIndexByte(raw, ')')
	if end < 0 {
		return processInfo{}, ErrProcessUnknown
	}
	fields := strings.Fields(raw[end+1:])
	if len(fields) < 20 {
		return processInfo{}, ErrProcessUnknown
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return processInfo{}, err
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return processInfo{}, err
	}
	if _, err = strconv.ParseUint(fields[19], 10, 64); err != nil {
		return processInfo{}, err
	}
	// stat reports the leader's state and the thread group's num_threads.
	// A zombie leader can still have running threads. Require the leader to
	// be the only remaining thread before treating the process as exited.
	zombie := (fields[0] == "Z" || fields[0] == "X") && fields[17] == "1"
	return processInfo{pgid: pgid, parent: parent, zombie: zombie, stamp: fields[19]}, nil
}

func readProcess(pid int) (processInfo, error) {
	row, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return processInfo{}, err
	}
	info, err := parseLinuxStat(string(row))
	if err != nil {
		return info, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return info, err
	}
	id := strings.TrimSpace(string(boot))
	if id == "" {
		return info, ErrProcessUnknown
	}
	info.stamp = id + ":" + info.stamp
	return info, nil
}

func groupCandidates(_ int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(entries))
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 {
			ids = append(ids, pid)
		}
	}
	return ids, nil
}

func signalExact(id ports.ProcessIdentity, group int, sig unix.Signal) error {
	fd, err := unix.PidfdOpen(id.PID, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	current, err := readProcess(id.PID)
	if err != nil {
		return err
	}
	if current.zombie || (group != 0 && current.pgid != group) || current.identity(id.PID) != id {
		return unix.ESRCH
	}
	return unix.PidfdSendSignal(fd, sig, nil, 0)
}
