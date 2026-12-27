package platform

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReapedForkWitness(t *testing.T) {
	requireActivityProcessReader(t)
	for _, test := range []struct {
		name    string
		argv    []string
		noForks bool
		code    int
	}{
		{"no fork", []string{"/usr/bin/true"}, true, 0},
		{"short lived fork", []string{"/bin/sh", "-c", "/usr/bin/true & wait"}, false, 0},
		{"failed process without fork", []string{"/bin/sh", "-c", "exit 7"}, true, 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var leader ports.ProcessIdentity
			var reaped bool
			result, err := (Executor{}).Run(ctx, ports.ExecRequest{
				Argv: test.argv, Directory: t.TempDir(), NewSession: true,
			}, ports.ExecHooks{
				Started: func(group ports.ProcessGroup) error { leader = group.Leader; return nil },
				Reaped: func(_ context.Context, id ports.ProcessIdentity, noForks bool) {
					reaped = true
					if id != leader || noForks != test.noForks {
						t.Errorf("reap witness = (%+v, %v), want (%+v, %v)", id, noForks, leader, test.noForks)
					}
				},
			})
			if err != nil || !reaped || result.Cleanup != ports.ProcessExited || result.ExitCode == nil || *result.ExitCode != test.code {
				t.Fatalf("process did not complete with its reap witness: %+v, %v", result, err)
			}
		})
	}
}
