package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type watchQuery struct {
	ports.TaskQueries
	state string
	polls int
}

func (q *watchQuery) Status(_ context.Context, _ ports.Caller, r ports.StatusRequest) (ports.StatusView, error) {
	q.polls++
	state := "running"
	if q.polls == 2 {
		state = q.state
	}
	return ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: r.Target.TaskID}, State: ports.TaskState(state)}}, nil
}

func TestWatchTerminalAndInvalidInterval(t *testing.T) {
	for _, state := range []string{"completed", "blocked", "stopped", "failed"} {
		t.Run(state, func(t *testing.T) {
			q := &watchQuery{state: state}
			var out, stderr bytes.Buffer
			opts := Options{Gateway: &gateway.Gateway{Backend: gateway.Backend{Queries: q}}, Out: &out, Err: &stderr}
			task := "task-" + strings.Repeat("1", 32)
			if code := Run(t.Context(), opts, []string{"watch", task, "--interval", "1ms", "--json"}); code != 0 || q.polls != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), "Final: "+state) {
				t.Fatal(code, q.polls, out.String(), stderr.String())
			}
			if code := Run(t.Context(), opts, []string{"watch", task, "--interval", "0s"}); code == 0 || q.polls != 2 {
				t.Fatal(code)
			}
		})
	}
}
