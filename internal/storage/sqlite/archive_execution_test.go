package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type archiveGroupObservation struct {
	r2Inspector
	disposition ports.ProcessDisposition
	group       int
}

type archiveTxProbe struct {
	check func(context.Context, string) error
}

func (p archiveTxProbe) Prepare(ctx context.Context, _ ports.Worktree) (ports.ArchiveLocation, error) {
	return ports.ArchiveLocation{Name: "fixture"}, p.check(ctx, "present")
}

func (p archiveTxProbe) Archive(ctx context.Context, _ ports.Worktree, _ ports.ArchiveLocation, recorded bool) error {
	if recorded {
		return p.check(ctx, "archived")
	}
	return p.check(ctx, "archiving")
}

func (p archiveTxProbe) Restore(ctx context.Context, _ ports.Worktree, _ ports.ArchiveLocation) error {
	return p.check(ctx, "restoring")
}

func (p archiveTxProbe) Path(_ ports.Worktree, loc ports.ArchiveLocation) string {
	return loc.Name
}

func TestArchiveCallbacksReleaseWritersAndPreserveIntent(t *testing.T) {
	s, ctx, fixture := fixtureLocal(t)
	if err := InitializeParents(ctx, s.path); err != nil {
		t.Fatal(err)
	}
	p, err := OpenParents(ctx, s.path, s.codec, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	spec, err := contract.CanonicalJSON(fixture.Spec.Document)
	if err != nil {
		t.Fatal(err)
	}
	run := ports.RunID("run-00000000000000000000000000000012")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?,?,'initial','settled','completed',1,2)`, run, fixtureTask); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET status='completed',active_run_id=?,spec_sha256=?,
			worktree_path=?,branch=? WHERE id=?`, run, contract.SHA256(spec),
			filepath.Join(t.TempDir(), string(fixtureTask)), "ato/"+string(fixtureTask), fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	checkState := func(ctx context.Context, want string) error {
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := p.write(short, func(*sql.Tx) error { return nil }); err != nil {
			return err
		}
		return s.write(short, func(tx *sql.Tx) error {
			row, err := s.task(short, tx, fixtureTask)
			if err != nil {
				return err
			}
			saved, event, err := readArchive(short, tx, fixtureTask)
			if err != nil {
				return err
			}
			wantEvent := map[string]string{
				"archiving": ports.WorktreeArchiveIntentEvent,
				"archived":  ports.WorktreeArchivedEvent,
				"restoring": ports.WorktreeRestoreIntentEvent,
			}[want]
			if row.WorktreeState != want || event != wantEvent || event != "" && saved.Revision > row.Revision {
				t.Fatalf("callback state=%s event=%s saved=%+v, want %s and %s", row.WorktreeState, event, saved, want, wantEvent)
			}
			return nil
		})
	}
	fault := errors.New("simulated filesystem fault")
	var calls []string
	restore, cancelRestore := context.WithCancel(ctx)
	defer cancelRestore()
	fs := archiveTxProbe{check: func(ctx context.Context, want string) error {
		calls = append(calls, want)
		if err := checkState(ctx, want); err != nil {
			return err
		}
		if len(calls) == 2 {
			if err := s.write(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE tasks SET revision=revision+1 WHERE id=?", fixtureTask)
				return err
			}); err != nil {
				return err
			}
			return fault
		}
		if want == "restoring" {
			cancelRestore()
		}
		return nil
	}}
	req := ports.WorktreeArchiveRequest{TaskID: fixtureTask, Confirm: true}
	readonly, err := OpenLocal(ctx, s.path, s.codec, "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { readonly.Close() })
	if _, err := readonly.ArchiveWorktree(ctx, p, req, fs); !record.Is(err, ports.ErrForbidden) || len(calls) != 0 {
		t.Fatalf("invalid writer reached a filesystem callback: calls=%v err=%v", calls, err)
	}
	if _, err := s.ArchiveWorktree(ctx, p, req, fs); !errors.Is(err, fault) {
		t.Fatalf("expected filesystem fault after durable intent: %v", err)
	}
	for _, want := range []string{"archived", "archived", "present"} {
		req.Restore = want == "present"
		callCtx := ctx
		if req.Restore {
			callCtx = restore
		}
		got, err := s.ArchiveWorktree(callCtx, p, req, fs)
		if err != nil || got.State != want {
			t.Fatalf("archive receipt=%+v, want state %s: %v", got, want, err)
		}
	}
	if strings.Join(calls, ",") != "present,archiving,archiving,archived,restoring" {
		t.Fatalf("unexpected callbacks on retry or restore: %v", calls)
	}
	if err := s.read(ctx, func(tx *sql.Tx) error {
		saved, event, err := readArchive(ctx, tx, fixtureTask)
		if err == nil && (event != ports.WorktreeRestoredEvent || saved.Location.Name != "fixture") {
			t.Fatalf("restore receipt was not recorded: %s %+v", event, saved)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func (p *archiveGroupObservation) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: id, Disposition: p.disposition, GroupID: &p.group}, nil
}

func TestArchiveRecycledProcessGroup(t *testing.T) {
	original := ports.ProcessIdentity{PID: 42, Birth: strings.Repeat("a", 64)}
	current := ports.ProcessIdentity{PID: 42, Birth: strings.Repeat("b", 64)}
	p := archiveGroupObservation{r2Inspector: r2Inspector{members: []ports.ProcessIdentity{current}}, disposition: ports.ProcessOther, group: 42}
	if err := archiveProcessExited(t.Context(), &p, original); err != nil {
		t.Fatalf("recycled group blocked archive: %v", err)
	}
	p.group = 12
	if err := archiveProcessExited(t.Context(), &p, original); err == nil {
		t.Fatal("accepted a group with unresolved membership")
	}
	p.group = 42
	p.disposition = ports.ProcessLive
	if err := archiveProcessExited(t.Context(), &p, original); err == nil {
		t.Fatal("accepted an active task process")
	}
}
