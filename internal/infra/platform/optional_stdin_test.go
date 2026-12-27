package platform

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestOptionalInputCanBeIgnored(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"ignore", "exec sleep 0.1"}, {"exit", "exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var group ports.ProcessGroup
			result, err := (Executor{}).Run(ctx, ports.ExecRequest{
				Argv: []string{"/bin/sh", "-c", tc.script}, Directory: tempRoot(t), NewSession: true,
				Stdin: bytes.Repeat([]byte{'x'}, 256*1024),
			}, ports.ExecHooks{Started: func(observed ports.ProcessGroup) error {
				group = observed
				return nil
			}})
			if err != nil || result.Code != OK || result.ExitCode == nil || *result.ExitCode != 0 || result.Cleanup != ports.ProcessExited {
				t.Fatalf("child exit: %+v, %v", result, err)
			}
			members, err := (Inspector{}).Members(ctx, group.PGID)
			if err != nil || group.Leader.Birth == "" || len(members) != 0 {
				t.Fatalf("group left after exit: %+v, members %v, error %v", group, members, err)
			}
		})
	}
}

func TestExecutableLookupFailureRequiresAnUnstartedChild(t *testing.T) {
	dir := tempRoot(t)
	request := ports.ExecRequest{Argv: []string{filepath.Join(dir, "missing")}, Directory: dir, NewSession: true}
	started := false
	hooks := ports.ExecHooks{Started: func(ports.ProcessGroup) error { started = true; return exec.ErrNotFound }}
	first, err := (Executor{}).Run(t.Context(), request, hooks)
	if !errors.Is(err, exec.ErrNotFound) || first.Cleanup != ports.ProcessAbsent || started {
		t.Fatalf("failed lookup: %+v, %v, started=%t", first, err, started)
	}
	request.Argv = []string{"/bin/sleep", "1"}
	second, err := (Executor{}).Run(t.Context(), request, hooks)
	if !errors.Is(err, exec.ErrNotFound) || second.Cleanup != ports.ProcessUnknown || !started {
		t.Fatalf("failed post-spawn hook: %+v, %v, started=%t", second, err, started)
	}
}

func TestFailedStreamAllowsChildToCleanUpAfterEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sourceErr := errors.New("incomplete source")
	req := ports.ExecRequest{
		Argv:      []string{"/bin/sh", "-c", "/bin/cat >/dev/null && /bin/sleep 0.2 && printf cleaned; exit 2"},
		Directory: tempRoot(t), NewSession: true,
	}
	result, err := (Executor{}).RunStream(ctx, req, ports.ExecHooks{}, func(w io.Writer) error {
		_, err := io.WriteString(w, "partial")
		return errors.Join(err, sourceErr)
	})
	if !errors.Is(err, sourceErr) || result.Cleanup != ports.ProcessExited || result.ExitCode == nil ||
		*result.ExitCode != 2 || string(result.Stdout) != "cleaned" {
		t.Fatalf("child cleanup after source error: %+v (%v)", result, err)
	}
}
