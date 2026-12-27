package platform

import (
	"bytes"
	"context"
	"errors"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"strings"
	"testing"
	"time"
)

func TestDrainAfterExitReadsThroughVerdict(t *testing.T) {
	payload := strings.Repeat("x", 768) + "{\"verdict\":\"approve\"}\n"
	reader := strings.NewReader(payload)
	got := drain(t.Context(), 4096, func(_ context.Context, b []byte) (int, error) { return reader.Read(b[:min(len(b), 7)]) })
	if got.err != nil || got.truncated || string(got.data) != payload {
		t.Fatalf("post-exit drain kept %d of %d bytes: %v", len(got.data), len(payload), got.err)
	}
}
func TestProcessInputAndCallbacksReleaseGroup(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		timeout      bool
	}{
		{"consume", "wc -c", false}, {"timeout", "exec sleep 30", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := tempRoot(t)
			limit := 8 * time.Second
			if tc.timeout {
				limit = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			var group ports.ProcessGroup
			res, err := (Executor{}).Run(ctx, ports.ExecRequest{Argv: []string{"/bin/sh", "-c", tc.script}, Directory: root, NewSession: true, Stdin: bytes.Repeat([]byte{'x'}, 256*1024)}, ports.ExecHooks{Started: func(g ports.ProcessGroup) error { group = g; return nil }})
			if tc.timeout {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("deadline did not stop the child: %+v %v", res, err)
				}
			} else if err != nil || res.ExitCode == nil || *res.ExitCode != 0 || res.Code != OK {
				t.Fatalf("completed child: %+v %v", res, err)
			}
			if tc.name == "consume" && strings.TrimSpace(string(res.Stdout)) != "262144" {
				t.Errorf("read %q bytes", res.Stdout)
			}
			live, err := (Inspector{}).Members(t.Context(), group.PGID)
			if err != nil || group.Leader.Birth == "" || len(live) != 0 {
				t.Fatalf("registered group %v survived cleanup: %v %v", group, live, err)
			}
		})
	}
	t.Run("stop_hook_error", func(t *testing.T) {
		sentinel := errors.New("synthetic stop callback")
		var group ports.ProcessGroup
		polls := 0
		result, err := (Executor{}).Run(t.Context(), ports.ExecRequest{Argv: []string{"/bin/sleep", "15"}, Directory: tempRoot(t), NewSession: true}, ports.ExecHooks{Started: func(g ports.ProcessGroup) error { group = g; return nil }, Stop: func(context.Context) (bool, error) {
			polls++
			if polls >= 3 {
				return false, sentinel
			}
			return false, nil
		}})
		members, inspect := (Inspector{}).Members(t.Context(), group.PGID)
		if !errors.Is(err, sentinel) || inspect != nil || len(members) != 0 || result.Cleanup != ports.ProcessExited {
			t.Fatalf("stop callback cleanup: %+v members=%v stop=%v inspect=%v", result, members, err, inspect)
		}
	})
}
