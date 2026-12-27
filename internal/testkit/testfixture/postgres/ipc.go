package postgresfixture

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ipcIdentity struct {
	key     uint32
	creator int
}

type ipcSegment struct {
	ipcIdentity
	owner       string
	attachments int
}

type ipcWitness struct {
	id int
	ipcIdentity
}

type ipcOperations struct {
	inventory   func(context.Context) (map[int]ipcSegment, error)
	inodeKey    func(string) (uint32, error)
	creatorGone func(int) bool
	remove      func(context.Context, int) error
	owner       string
}

type ipcCleanup struct {
	data           string
	ops            ipcOperations
	before         map[int]struct{}
	inodeKey       uint32
	witness        *ipcWitness
	observationErr error
}

func beginIPC(ctx context.Context, data string, ops ipcOperations, slots uint32) (*ipcCleanup, error) {
	inventory, err := ops.inventory(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkIPCSlots(len(inventory), slots); err != nil {
		return nil, err
	}
	before := make(map[int]struct{}, len(inventory))
	for id := range inventory {
		before[id] = struct{}{}
	}
	if err := os.Mkdir(data, 0o700); err != nil {
		return nil, err
	}
	key, err := ops.inodeKey(data)
	if err != nil {
		return nil, err
	}
	return &ipcCleanup{data: data, ops: ops, before: before, inodeKey: key}, nil
}

func checkIPCSlots(used int, slots uint32) error {
	if uint64(used) >= uint64(slots) {
		return fmt.Errorf("all %d/%d System V shared memory slots are occupied; inspect ipcs -m -a before retrying", used, slots)
	}
	return nil
}

func (s *ipcCleanup) observe() error {
	if s.observationErr == nil {
		s.observationErr = s.readWitness()
	}
	return s.observationErr
}

func (s *ipcCleanup) readWitness() error {
	path := filepath.Join(s.data, "postmaster.pid")
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	lines := strings.Split(string(content), "\n")
	if len(lines) < 7 || strings.TrimSpace(lines[6]) == "" {
		return nil // Startup has yet to publish an IPC segment.
	}
	data, err := filepath.EvalSymlinks(s.data)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(lines[1]) {
		return fmt.Errorf("postmaster.pid does not belong to %s", s.data)
	}
	recorded, err := filepath.EvalSymlinks(lines[1])
	if err != nil || recorded != data {
		return fmt.Errorf("postmaster.pid does not belong to %s", s.data)
	}

	fields := strings.Fields(lines[6])
	if len(fields) != 2 {
		return fmt.Errorf("invalid IPC identity in %s", path)
	}
	key, keyErr := parseLockFileKey(fields[0])
	id, idErr := strconv.ParseUint(fields[1], 10, 31)
	pid, pidErr := strconv.ParseInt(strings.TrimSpace(lines[0]), 10, 32)
	if keyErr != nil || idErr != nil || pidErr != nil {
		return fmt.Errorf("invalid IPC identity in %s", path)
	}
	witness := ipcWitness{id: int(id), ipcIdentity: ipcIdentity{key: key, creator: int(pid)}}
	if s.witness != nil && *s.witness != witness {
		return fmt.Errorf("postmaster identity changed at %s", s.data)
	}
	if _, old := s.before[int(id)]; old || pid <= 0 {
		return nil
	}
	s.witness = &witness
	return nil
}

// PostgreSQL can print a signed key after converting it to unsigned long.
func parseLockFileKey(value string) (uint32, error) {
	if strings.HasPrefix(value, "-") {
		n, err := strconv.ParseInt(value, 10, 32)
		return uint32(n), err
	}
	n, err := strconv.ParseUint(value, 10, 64)
	return uint32(n), err
}

func (s *ipcCleanup) finish(ctx context.Context, logf func(string, ...any)) error {
	if s.observationErr != nil {
		return s.observationErr
	}
	inventory, err := s.ops.inventory(ctx)
	if err != nil {
		return err
	}
	for id, row := range inventory {
		_, old := s.before[id]
		witnessed := s.witness != nil && s.witness.id == id
		if old || (!witnessed && row.key != s.inodeKey) {
			continue
		}
		// The inode key is a hint. A lock file and the kernel must agree.
		if !witnessed || s.witness.ipcIdentity != row.ipcIdentity || row.owner != s.ops.owner {
			return fmt.Errorf("unresolved PostgreSQL test segment: %s", s.describe(id, row))
		}
	}
	if s.witness == nil {
		return nil
	}
	id := s.witness.id
	row, found := inventory[id]
	if !found {
		return nil
	}
	description := s.describe(id, row)
	if !s.ops.creatorGone(row.creator) {
		return fmt.Errorf("unresolved PostgreSQL test segment: %s", description)
	}

	// Backends can detach asynchronously after an abnormal postmaster exit.
	deadline := time.Now().Add(5 * time.Second)
	for {
		current, err := s.ops.inventory(ctx)
		if err != nil {
			return err
		}
		now, found := current[id]
		if !found {
			return nil
		}
		if now.ipcIdentity != row.ipcIdentity || now.owner != row.owner {
			return fmt.Errorf("PostgreSQL test segment changed during cleanup: %s", description)
		}
		if now.attachments == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("PostgreSQL test segment changed during cleanup: %s (still attached)", description)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !s.ops.creatorGone(row.creator) {
		return fmt.Errorf("PostgreSQL test segment changed during cleanup: %s", description)
	}
	if err := s.ops.remove(ctx, id); err != nil {
		return fmt.Errorf("remove PostgreSQL test segment %s: %w", description, err)
	}
	remaining, err := s.ops.inventory(ctx)
	if err != nil {
		return err
	}
	if _, found := remaining[id]; found {
		return fmt.Errorf("PostgreSQL test segment still present: %s", description)
	}
	logf("Removed orphaned PostgreSQL test segment: %s", description)
	return nil
}

func (s *ipcCleanup) describe(id int, row ipcSegment) string {
	return fmt.Sprintf("PGDATA=%s shmid=%d key=%#x creator=%d attachments=%d",
		s.data, id, row.key, row.creator, row.attachments)
}
