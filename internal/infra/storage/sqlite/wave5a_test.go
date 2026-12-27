package sqlite

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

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
			must(t, f.SettleStopWithChild(f.ctx, req, process, &observedChild, tc.observed))
			run, err := f.Run(f.ctx, *req.ExpectedRun)
			if err != nil || run.State != ports.RunSettled || run.Reason == nil || *run.Reason != ports.ErrHostCheckHandoffPending {
				t.Fatalf("STOP changed the settled run outcome: %+v (%v)", run, err)
			}
			var pid *int
			var birth *string
			err = f.reader.QueryRowContext(f.ctx, "SELECT child_pid,child_pid_identity FROM runs WHERE id=?", *req.ExpectedRun).Scan(&pid, &birth)
			must(t, err)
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
