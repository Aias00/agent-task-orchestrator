package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStopObservationRecovery(t *testing.T) {
	// The target cannot exit successfully until a poll after recovery releases
	// it. Its PID and single launch marker distinguish survival from a relaunch.
	const script = `printf '%s\n' "$$" >> started
while test ! -f release; do /bin/sleep .02; done
printf 'terminal\n'`
	lost := &ports.APIError{Code: ports.ErrBindingChanged}
	for _, tc := range []struct {
		name string
		want error
		stop bool
	}{
		{name: "recovered"},
		{name: "busy_then_recovered"},
		{name: "persistent", want: ErrStopObservation},
		{name: "explicit_stop", stop: true},
		{name: "stop_on_recheck", stop: true},
		{name: "ownership_lost", want: lost},
		{name: "ownership_lost_on_recheck", want: lost},
		{name: "cancel", want: context.Canceled},
		{name: "outer_deadline", want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := tempRoot(t)
			parent := context.WithoutCancel(t.Context())
			ctx, cancel := context.WithCancel(parent)
			if tc.name == "outer_deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(parent, 2*time.Second)
			}
			defer cancel()
			watch := time.AfterFunc(8*time.Second, cancel)
			defer watch.Stop()
			var group ports.ProcessGroup
			var dispatched, reaped ports.ProcessIdentity
			var launches, dispatches, reaps, polls int
			hooks := ports.ExecHooks{
				Started: func(g ports.ProcessGroup) error {
					launches++
					group = g
					return nil
				},
				Dispatched: func(id ports.ProcessIdentity) { dispatches++; dispatched = id },
				Reaped:     func(_ context.Context, id ports.ProcessIdentity, _ bool) { reaps++; reaped = id },
				Stop: func(ctx context.Context) (bool, error) {
					if _, bounded := ctx.Deadline(); bounded && tc.name != "outer_deadline" {
						return false, errors.New("unexpected execution deadline")
					}
					if dispatched.PID == 0 {
						return false, nil
					}
					if _, err := os.Stat(filepath.Join(dir, "started")); errors.Is(err, os.ErrNotExist) {
						return false, nil
					} else if err != nil {
						return false, err
					}
					polls++
					switch tc.name {
					case "explicit_stop":
						return true, nil
					case "ownership_lost":
						return false, lost
					case "busy_then_recovered":
						if polls == 1 {
							return false, &ports.APIError{Code: ports.ErrBusy, Message: "private query text"}
						}
					case "cancel":
						cancel()
						return false, context.DeadlineExceeded
					case "outer_deadline":
						<-ctx.Done()
						return false, ctx.Err()
					}
					if polls == 1 || tc.name == "persistent" {
						read, done := context.WithTimeout(ctx, time.Millisecond)
						defer done()
						<-read.Done()
						return false, fmt.Errorf("private query text: %w", read.Err())
					}
					switch tc.name {
					case "stop_on_recheck":
						return true, nil
					case "ownership_lost_on_recheck":
						return false, lost
					}
					return false, os.WriteFile(filepath.Join(dir, "release"), nil, 0600)
				},
			}
			res, err := (Executor{}).Run(ctx, ports.ExecRequest{Argv: []string{"/bin/sh", "-c", script},
				Directory: dir, Env: []string{}, NewSession: true}, hooks)
			if launches != 1 || dispatches != 1 || reaps != 1 || group.Leader != dispatched || dispatched != reaped {
				t.Fatalf("launches=%d dispatches=%d reaps=%d group=%+v dispatched=%+v reaped=%+v err=%v", launches, dispatches, reaps, group, dispatched, reaped, err)
			}
			marker, readErr := os.ReadFile(filepath.Join(dir, "started"))
			if readErr != nil || string(marker) != fmt.Sprintln(group.Leader.PID) {
				t.Fatalf("unexpected target launches %q, %v", marker, readErr)
			}
			members, inspectErr := (Inspector{}).Members(t.Context(), group.PGID)
			if inspectErr != nil || len(members) != 0 || res.Cleanup != ports.ProcessExited || res.ExitCode == nil {
				t.Fatalf("cleanup=%+v members=%v inspect=%v run=%v", res, members, inspectErr, err)
			}
			if !errors.Is(err, tc.want) || (res.Code == ports.ErrStopped) != tc.stop {
				t.Fatalf("result=%+v polls=%d err=%v, want stop=%t error=%v", res, polls, err, tc.stop, tc.want)
			}
			if tc.name == "recovered" || tc.name == "busy_then_recovered" {
				if polls < 2 || res.Code != OK || *res.ExitCode != 0 || string(res.Stdout) != "terminal\n" {
					t.Fatalf("child did not complete once: %+v polls=%d", res, polls)
				}
				return
			}
			if *res.ExitCode >= 0 || len(res.Stdout) != 0 {
				t.Fatalf("unconfirmed run continued: %+v", res)
			}
			wantPolls := 1
			switch tc.name {
			case "persistent", "ownership_lost_on_recheck", "stop_on_recheck":
				wantPolls = 2
			}
			if polls != wantPolls || errors.Is(err, ErrStopObservation) != (tc.want == ErrStopObservation) ||
				err != nil && strings.Contains(err.Error(), "private query text") {
				t.Fatalf("observation failed closed incorrectly: polls=%d err=%v", polls, err)
			}
		})
	}
	for _, gate := range []string{"before_start", "before_dispatch"} {
		t.Run(gate, func(t *testing.T) {
			started, dispatched, failures := false, false, 0
			hooks := ports.ExecHooks{
				Started:    func(ports.ProcessGroup) error { started = true; return nil },
				Dispatched: func(ports.ProcessIdentity) { dispatched = true },
				Stop: func(context.Context) (bool, error) {
					if started == (gate == "before_dispatch") {
						failures++
						if failures == 1 {
							return false, context.DeadlineExceeded
						}
					}
					return false, nil
				},
			}
			_, err := (Executor{}).Run(t.Context(), ports.ExecRequest{Argv: []string{"/bin/sh", "-c", "exit 0"}, Directory: tempRoot(t), Env: []string{}}, hooks)
			if !errors.Is(err, ErrStopObservation) || failures != 1 || dispatched || started != (gate == "before_dispatch") {
				t.Fatalf("gate failure: started=%t dispatched=%t failures=%d err=%v", started, dispatched, failures, err)
			}
		})
	}
}
