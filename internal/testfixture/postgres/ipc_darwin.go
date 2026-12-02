package postgresfixture

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/platformprobe"
	"golang.org/x/sys/unix"
)

var unresolved atomic.Bool

func trackIPC(t *testing.T, data string, preserve func()) func() {
	t.Helper()
	if unresolved.Load() {
		t.Fatal("a previous PostgreSQL fixture left an unresolved IPC segment")
	}
	state, err := startDarwinIPC(data)
	if err != nil {
		t.Fatalf("PostgreSQL fixture IPC preflight: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := state.finish(ctx, t.Logf); err != nil {
			preserve()
			unresolved.Store(true)
			t.Errorf("PostgreSQL fixture IPC cleanup: %v", err)
		}
	})
	return func() {
		if err := state.observe(); err != nil {
			t.Errorf("PostgreSQL fixture IPC identity: %v", err)
		}
	}
}

func startDarwinIPC(data string) (*ipcCleanup, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	limit, err := darwinIPCSlotLimit(ctx)
	if err != nil {
		return nil, err
	}
	owner, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return nil, fmt.Errorf("look up IPC owner: %w", err)
	}
	ops := ipcOperations{
		inventory: darwinInventory,
		inodeKey: func(path string) (uint32, error) {
			var stat unix.Stat_t
			err := unix.Stat(path, &stat)
			return uint32(stat.Ino), err
		},
		creatorGone: func(pid int) bool {
			return errors.Is(unix.Kill(pid, 0), unix.ESRCH)
		},
		remove: func(ctx context.Context, id int) error {
			_, err := ipcCommand(ctx, "/usr/bin/ipcrm", "-m", strconv.Itoa(id))
			return err
		},
		owner: owner.Username,
	}
	return beginIPC(ctx, data, ops, limit)
}

func preflightIPC(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	limit, err := darwinIPCSlotLimit(ctx)
	if err != nil {
		return err
	}
	segments, err := darwinInventory(ctx)
	if err != nil {
		return err
	}
	return checkIPCSlots(len(segments), limit)
}

func darwinIPCSlotLimit(ctx context.Context) (uint32, error) {
	if err := platformprobe.CheckIPCSandbox(); err != nil {
		return 0, err
	}
	output, err := ipcCommand(ctx, "/usr/sbin/sysctl", "-n", "kern.sysv.shmmni")
	if err != nil {
		return 0, err
	}
	limit, err := strconv.ParseUint(strings.TrimSpace(string(output)), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parse kern.sysv.shmmni: %w", err)
	}
	return uint32(limit), nil
}

func ipcCommand(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", path, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func darwinInventory(ctx context.Context) (map[int]ipcSegment, error) {
	output, err := ipcCommand(ctx, "/usr/bin/ipcs", "-m", "-a")
	if err != nil {
		return nil, err
	}
	return parseDarwinInventory(string(output))
}

func parseDarwinInventory(output string) (map[int]ipcSegment, error) {
	columns := strings.Fields("T ID KEY MODE OWNER GROUP CREATOR CGROUP NATTCH SEGSZ CPID LPID")
	rows := make(map[int]ipcSegment)
	var header, section bool
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0, strings.HasPrefix(line, "IPC status from "):
			continue
		case strings.TrimSpace(line) == "Shared Memory:":
			section = true
		case fields[0] == "T" && len(fields) >= len(columns) && slices.Equal(fields[:len(columns)], columns):
			header = true
		case fields[0] == "m" && header && section && len(fields) >= len(columns):
			id, idErr := strconv.ParseUint(fields[1], 10, 31)
			key, keyErr := strconv.ParseUint(strings.TrimPrefix(fields[2], "0x"), 16, 32)
			attachments, attErr := strconv.ParseUint(fields[8], 10, 31)
			creator, creatorErr := strconv.ParseUint(fields[10], 10, 31)
			if _, duplicate := rows[int(id)]; duplicate || idErr != nil || keyErr != nil || attErr != nil || creatorErr != nil {
				return nil, fmt.Errorf("invalid ipcs shared memory row: %q", line)
			}
			rows[int(id)] = ipcSegment{
				ipcIdentity: ipcIdentity{key: uint32(key), creator: int(creator)},
				owner:       fields[4],
				attachments: int(attachments),
			}
		default:
			return nil, fmt.Errorf("unexpected ipcs shared memory output: %q", line)
		}
	}
	if !header || !section {
		return nil, errors.New("incomplete ipcs shared memory inventory")
	}
	return rows, nil
}

func beginRehearsal(_ context.Context, data string) (*ipcCleanup, error) { return startDarwinIPC(data) }
