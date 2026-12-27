package postgresfixture

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const fixtureOwner = "fixture"

var fixtureSegment = ipcSegment{ipcIdentity: ipcIdentity{key: 991, creator: 321}, owner: fixtureOwner}

type scriptedIPC struct {
	snapshots []map[int]ipcSegment
	gone      []bool
	calls     []string
	logs      []string
}

func (f *scriptedIPC) begin(t *testing.T) *ipcCleanup {
	t.Helper()
	ops := ipcOperations{
		inventory: func(context.Context) (map[int]ipcSegment, error) {
			f.calls = append(f.calls, "inventory")
			if len(f.snapshots) == 0 {
				t.Fatal("unexpected inventory request")
			}
			next := f.snapshots[0]
			f.snapshots = f.snapshots[1:]
			return next, nil
		},
		inodeKey: func(string) (uint32, error) { return fixtureSegment.key, nil },
		creatorGone: func(pid int) bool {
			f.calls = append(f.calls, fmt.Sprintf("creator:%d", pid))
			if len(f.gone) == 0 {
				t.Fatal("unexpected creator check")
			}
			next := f.gone[0]
			f.gone = f.gone[1:]
			return next
		},
		remove: func(_ context.Context, id int) error {
			f.calls = append(f.calls, fmt.Sprintf("remove:%d", id))
			return nil
		},
		owner: fixtureOwner,
	}
	state, err := beginIPC(t.Context(), filepath.Join(t.TempDir(), "db"), ops, 16)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (f *scriptedIPC) logf(format string, args ...any) {
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}

func (f *scriptedIPC) requireCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) || len(f.snapshots) != 0 || len(f.gone) != 0 {
		t.Fatalf("IPC calls = %v, want %v; unused snapshots=%d creator checks=%d", f.calls, want, len(f.snapshots), len(f.gone))
	}
}

func publishPostmaster(t *testing.T, data string, id int, identity ipcIdentity) {
	t.Helper()
	lock := fmt.Sprintf("%d\n%s\n0\n55432\n/tmp\n\n%d %d\n", identity.creator, data, identity.key, id)
	if err := os.WriteFile(filepath.Join(data, "postmaster.pid"), []byte(lock), 0o600); err != nil {
		t.Fatal(err)
	}
}

func observePostmaster(t *testing.T, state *ipcCleanup, id int, identity ipcIdentity) {
	t.Helper()
	publishPostmaster(t, state.data, id, identity)
	if err := state.observe(); err != nil {
		t.Fatal(err)
	}
}

func requireIPCError(t *testing.T, err error, want ...string) {
	t.Helper()
	for _, part := range want {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Fatalf("cleanup error = %v, want %q", err, part)
		}
	}
}

func TestIPCOnlyRemoveVerifiedNewSegment(t *testing.T) {
	before := map[int]ipcSegment{1: fixtureSegment}
	unrelated := ipcSegment{ipcIdentity: ipcIdentity{key: 992, creator: 600}, owner: fixtureOwner}
	after := map[int]ipcSegment{1: fixtureSegment, 9: unrelated, 17: fixtureSegment}
	remaining := map[int]ipcSegment{1: fixtureSegment, 9: unrelated}
	for _, tc := range []struct {
		name string
		last map[int]ipcSegment
	}{
		{name: "old_ID_with_same_key", last: remaining},
		{name: "removal_not_confirmed", last: after},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := scriptedIPC{
				snapshots: []map[int]ipcSegment{before, after, after, tc.last},
				gone:      []bool{true, true},
			}
			state := f.begin(t)
			observePostmaster(t, state, 17, fixtureSegment.ipcIdentity)
			err := state.finish(t.Context(), f.logf)
			f.requireCalls(t, "inventory", "inventory", "creator:321", "inventory", "creator:321", "remove:17", "inventory")
			if _, stillPresent := tc.last[17]; stillPresent {
				requireIPCError(t, err, "still present", "shmid=17")
				if len(f.logs) != 0 {
					t.Fatalf("reported unconfirmed removal: %v", f.logs)
				}
				return
			}
			if err != nil || len(f.logs) != 1 || !strings.Contains(f.logs[0], "shmid=17") {
				t.Fatalf("cleanup result = %v, logs = %v", err, f.logs)
			}
		})
	}
}

func TestIPCKeepAmbiguousSegmentAndReport(t *testing.T) {
	for _, tc := range []struct {
		name      string
		witnessID int
		row       ipcSegment
	}{
		{name: "no_lock_file", row: fixtureSegment},
		{name: "lock_file_references_old_ID", witnessID: 1, row: fixtureSegment},
		{name: "different_owner", witnessID: 17, row: ipcSegment{ipcIdentity: fixtureSegment.ipcIdentity, owner: "other"}},
		{name: "different_creator", witnessID: 17, row: ipcSegment{ipcIdentity: ipcIdentity{key: 991, creator: 322}, owner: fixtureOwner}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := scriptedIPC{snapshots: []map[int]ipcSegment{{1: fixtureSegment}, {17: tc.row}}}
			state := f.begin(t)
			if tc.witnessID != 0 {
				publishPostmaster(t, state.data, tc.witnessID, fixtureSegment.ipcIdentity)
			}
			if err := state.observe(); err != nil {
				t.Fatal(err)
			}
			requireIPCError(t, state.finish(t.Context(), f.logf), "unresolved PostgreSQL test segment", "shmid=17", state.data)
			f.requireCalls(t, "inventory", "inventory")
		})
	}
}

func TestIPCRecheckCreatorBeforeRemoval(t *testing.T) {
	rows := map[int]ipcSegment{17: fixtureSegment}
	changedCreator := fixtureSegment
	changedCreator.creator++
	changedOwner := fixtureSegment
	changedOwner.owner = "other"
	for _, tc := range []struct {
		name string
		row  ipcSegment
		gone []bool
	}{
		{name: "creator_PID_present_again", row: fixtureSegment, gone: []bool{true, false}},
		{name: "kernel_creator_changed", row: changedCreator, gone: []bool{true}},
		{name: "kernel_owner_changed", row: changedOwner, gone: []bool{true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := scriptedIPC{
				snapshots: []map[int]ipcSegment{nil, rows, {17: tc.row}},
				gone:      tc.gone,
			}
			state := f.begin(t)
			observePostmaster(t, state, 17, fixtureSegment.ipcIdentity)
			requireIPCError(t, state.finish(t.Context(), f.logf), "changed during cleanup", "shmid=17")
			want := []string{"inventory", "inventory", "creator:321", "inventory"}
			if len(tc.gone) == 2 {
				want = append(want, "creator:321")
			}
			f.requireCalls(t, want...)
		})
	}
	t.Run("postmaster_identity_changed", func(t *testing.T) {
		f := scriptedIPC{snapshots: []map[int]ipcSegment{nil}}
		state := f.begin(t)
		observePostmaster(t, state, 17, fixtureSegment.ipcIdentity)
		publishPostmaster(t, state.data, 17, changedCreator.ipcIdentity)
		requireIPCError(t, state.observe(), "postmaster identity changed", state.data)
		requireIPCError(t, state.finish(t.Context(), f.logf), "postmaster identity changed", state.data)
		f.requireCalls(t, "inventory")
	})
}
