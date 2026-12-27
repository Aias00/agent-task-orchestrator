package platform

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestObserverSubprocessPromptModesAndStop(t *testing.T) {
	for _, pipe := range []bool{false, true} {
		for _, stop := range []bool{false, true} {
			t.Run(fmt.Sprintf("stdin=%t/stop=%t", pipe, stop), func(t *testing.T) {
				dir := tempRoot(t)
				ready, release := filepath.Join(dir, "ready"), filepath.Join(dir, "release")
				const prompt = "synthetic-prompt"
				script := `prompt=$1; test "$prompt" != stdin || IFS= read -r prompt; printf '%s' "$prompt"; : > "$2"; while test ! -f "$3"; do /bin/sleep .01; done`
				input := prompt
				var stdin []byte
				if pipe {
					input, stdin = "stdin", []byte(prompt+"\n")
				}
				req := ports.ExecRequest{Argv: []string{"/bin/sh", "-c", script, "observer-fixture", input, ready, release},
					Stdin: stdin, Directory: dir, NewSession: true, Env: []string{}}
				var started []ports.ProcessGroup
				polls := 0
				var lifetimeErr error
				ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
				defer cancel()
				timer := time.AfterFunc(5*time.Second, cancel)
				defer timer.Stop()
				// This test's lifecycle is bounded by the test deadline. The
				// executor sees STOP explicitly through its normal hook.
				got, err := (Executor{}).Run(ctx, req, ports.ExecHooks{
					Started: func(g ports.ProcessGroup) error { started = append(started, g); return nil },
					Stop: func(ctx context.Context) (bool, error) {
						if _, ok := ctx.Deadline(); ok {
							lifetimeErr = fmt.Errorf("execution hook received an implicit deadline")
							return false, lifetimeErr
						}
						if _, err := os.Stat(ready); os.IsNotExist(err) {
							return false, nil
						} else if err != nil {
							return false, err
						}
						polls++
						if polls < 4 {
							return false, nil
						}
						if stop {
							return true, nil
						}
						return false, os.WriteFile(release, nil, 0600)
					},
				})
				want := OK
				if stop {
					want = ports.ErrStopped
				}
				if err != nil || lifetimeErr != nil || got.Code != want || got.Cleanup != ports.ProcessExited ||
					string(got.Stdout) != prompt || len(started) != 1 || started[0].Leader.Birth == "" || polls < 4 {
					t.Fatalf("subprocess result=%+v, group=%+v, polls=%d, err=%v", got, started, polls, err)
				}
				members, err := (Inspector{}).Members(ctx, started[0].PGID)
				if err != nil || len(members) != 0 {
					t.Fatalf("subprocess group not reaped: %v (%v)", members, err)
				}
			})
		}
	}
}
