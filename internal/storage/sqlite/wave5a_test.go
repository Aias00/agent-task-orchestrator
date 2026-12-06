package sqlite

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestOpenParentCleanupLocalSchemas(t *testing.T) {
	for _, version := range []int{5, 6, 7, 8, 9} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "ato.db")
			if err := InitializeLocal(ctx, path); err != nil {
				t.Fatal(err)
			}
			raw, err := connect(path, "rw")
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(version)); err != nil {
				t.Fatal(err)
			}
			local, err := OpenParentCleanupLocal(ctx, path, fixtureCodec{}, nil)
			if local != nil {
				defer local.Close()
			}
			if version == 5 || version == 9 {
				if local != nil || !record.Is(err, ports.ErrLocalSchemaMismatch) {
					t.Fatalf("schema %d: opened=%t, err=%v, want %s", version, local != nil, err, ports.ErrLocalSchemaMismatch)
				}
			} else if err != nil || local == nil {
				t.Fatalf("schema %d: opened=%t, err=%v", version, local != nil, err)
			}
			var schema int
			if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schema); err != nil || schema != version {
				t.Fatalf("schema after opening = %d (%v), want %d", schema, err, version)
			}
		})
	}
}

func TestSettleStopWithSettledHostCheckChild(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observed ports.ProcessDisposition
		blocked  bool
		mismatch bool
		cleared  bool
	}{
		{name: "exited", observed: ports.ProcessExited, cleared: true},
		{name: "absent", observed: ports.ProcessAbsent, cleared: true},
		{name: "other", observed: ports.ProcessOther, cleared: true},
		{name: "child exited with other cleanup blocked", observed: ports.ProcessExited, blocked: true, cleared: true},
		{name: "unknown", observed: ports.ProcessUnknown},
		{name: "live", observed: ports.ProcessLive},
		{name: "mismatched birth", observed: ports.ProcessExited, mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, req, child := stoppedHostCheckFixture(t)
			observedChild := child
			if tc.mismatch {
				observedChild.Birth = "different-birth"
			}
			process := ports.ProcessExited
			if tc.blocked {
				process = ports.ProcessUnknown
			}
			if err := f.SettleStopWithChild(f.ctx, req, process, &observedChild, tc.observed); err != nil {
				t.Fatal(err)
			}
			run, err := f.Run(f.ctx, *req.ExpectedRun)
			if err != nil || run.State != ports.RunSettled || run.Reason == nil || *run.Reason != ports.ErrHostCheckHandoffPending {
				t.Fatalf("STOP changed the settled run outcome: %+v (%v)", run, err)
			}
			var pid *int
			var birth *string
			err = f.reader.QueryRowContext(f.ctx, "SELECT child_pid,child_pid_identity FROM runs WHERE id=?", *req.ExpectedRun).Scan(&pid, &birth)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cleared {
				if pid != nil || birth != nil {
					t.Fatal("STOP retained child process data after confirmed exit")
				}
			} else if pid == nil || *pid != child.PID || birth == nil || *birth != child.Birth {
				t.Fatal("STOP changed the child identity without matching cleanup evidence")
			}
		})
	}
}

func TestNotificationRollbackRequiresSettledHostCheckChildCleanup(t *testing.T) {
	for _, tc := range []struct {
		process ports.ProcessDisposition
		reason  ports.ErrorCode
	}{
		{process: ports.ProcessUnknown, reason: ports.ErrCleanupBlocked},
		{process: ports.ProcessExited, reason: ports.ErrStopped},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			f, req, child := stoppedHostCheckFixture(t)
			if err := f.SettleStop(f.ctx, req, tc.process); err != nil {
				t.Fatal(err)
			}
			task, err := f.Task(f.ctx, req.TaskID)
			if err != nil || task.Summary.Blocker == nil || *task.Summary.Blocker != tc.reason {
				t.Fatalf("task = %+v (%v), want reason %s", task.Summary, err, tc.reason)
			}
			if _, err := f.CommitDrain(f.ctx, "test-operator", ports.Drain); err != nil {
				t.Fatal(err)
			}
			if _, err := f.NotificationSchema(f.ctx, ports.NotificationRollback); !record.Is(err, ports.ErrHostCheckHandoffPending) {
				t.Fatalf("rollback with retained child = %v, want %s", err, ports.ErrHostCheckHandoffPending)
			}
			if err := f.SettleStopWithChild(f.ctx, req, ports.ProcessExited, &child, ports.ProcessExited); err != nil {
				t.Fatal(err)
			}
			if schema, err := f.NotificationSchema(f.ctx, ports.NotificationRollback); err != nil || schema != notificationRollbackSchema {
				t.Fatalf("rollback after cleanup = (%d, %v), want (%d, nil)", schema, err, notificationRollbackSchema)
			}
		})
	}
}

func stoppedHostCheckFixture(t *testing.T) (r2Fixture, ports.StopRequest, ports.ProcessIdentity) {
	t.Helper()
	f, offer, host, _, request := hostCheckFixture(t)
	// Only a check on the worker's host records its child PID in the local ledger.
	host.Identity.Node = offer.Identity.Node
	request.Plan.Execute.Executor = host.Identity
	opened := openHostCheckFixture(t, f, offer, request)
	ref := ports.HostCheckHandoffRef{Task: fixtureTask, Open: opened.Open.ID}
	lease, fresh, err := f.ClaimHostCheckHandoff(f.ctx, host, ref, ports.HostCheckClaim{
		Key: "claim", PlanSHA: opened.PlanSHA, TTL: time.Minute, Probe: hostProbe(ports.ObservationWitnessed),
	})
	if err != nil || !fresh {
		t.Fatalf("claim handoff: fresh=%t, err=%v", fresh, err)
	}
	child := ports.ProcessIdentity{PID: 12345, Birth: "host-check-child"}
	if err := f.RecordHostCheckProcess(f.ctx, host, ref, lease.Event.ID, child, false); err != nil {
		t.Fatalf("record host-check child: %v", err)
	}
	req := ports.StopRequest{TaskID: fixtureTask, ExpectedRun: opened.Open.RunID}
	if _, err := f.RequestStop(f.ctx, req); err != nil {
		t.Fatalf("request STOP: %v", err)
	}
	return f, req, child
}
