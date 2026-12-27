package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

const cliWaitFirst = "task-00000000000000000000000000000001"
const cliWaitSecond = "task-00000000000000000000000000000002"

type cliWaitQueries struct {
	ports.TaskQueries
	trace *ports.TraceRequest
}

func (q cliWaitQueries) Status(_ context.Context, _ ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	state := ports.TaskState("blocked")
	if req.Target.TaskID == cliWaitSecond {
		state = "queued"
	}
	return ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: req.Target.TaskID}, State: state}}, nil
}

func (q cliWaitQueries) Trace(_ context.Context, _ ports.Caller, req ports.TraceRequest) (ports.TraceView, error) {
	*q.trace = req
	return ports.TraceView{TaskID: req.Target.TaskID, Timeline: &ports.TimelinePage{TaskID: req.Target.TaskID, Version: 1}}, nil
}

func (cliWaitQueries) Authorize(context.Context, ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	return ports.AuthorizedScope{}, nil
}

func TestWaitCLI(t *testing.T) {
	q := cliWaitQueries{}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: q, Authorizer: q}}
	var out, stderr bytes.Buffer
	opts := Options{Host: &host.Services{Gateway: gw}, Out: &out, Err: &stderr}
	code := Run(t.Context(), opts, []string{"wait", cliWaitFirst, cliWaitSecond, "--all", "--until", "blocked,queued", "--timeout", "1s"})
	var reply envelope.Result
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil || code != 0 || !reply.OK {
		t.Fatalf("wait exit %d, output %s, stderr %s, decode error %v", code, &out, &stderr, err)
	}
	var waited host.WaitTasksResult
	if err := json.Unmarshal(reply.Data, &waited); err != nil || waited.Mode != "all" || waited.TimedOut || len(waited.Matched) != 2 {
		t.Fatalf("wait result = %+v, %v", waited, err)
	}
	for _, args := range [][]string{
		{"wait"}, {"wait", cliWaitFirst, cliWaitFirst}, {"wait", cliWaitFirst, "--timeout", "11m"},
		{"wait", cliWaitFirst, "--timeout", "0s"}, {"wait", cliWaitFirst, "--until", "blocked,"},
	} {
		out.Reset()
		reply = envelope.Result{}
		code := Run(t.Context(), Options{Out: &out, Err: &stderr}, args)
		if err := json.Unmarshal(out.Bytes(), &reply); err != nil || code != envelope.ExitCode(ports.ErrUsage) || reply.Error == nil || reply.Error.Code != ports.ErrUsage {
			t.Fatalf("wait %v exit %d, output %s, decode error %v", args, code, &out, err)
		}
	}
}

func TestTraceCLIEventKinds(t *testing.T) {
	var req ports.TraceRequest
	var out, stderr bytes.Buffer
	q := cliWaitQueries{trace: &req}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: q, Authorizer: q, Projector: presentation.New()}}
	code := Run(t.Context(), Options{Gateway: gw, Out: &out, Err: &stderr}, []string{
		"trace", cliWaitFirst, "--event-kind", "worker_started,worker_finished", "--event-kind=worker_started", "--page-cursor", "fixture-cursor", "--limit", "4",
	})
	if code != 0 || req.Timeline == nil || !slices.Equal(req.Timeline.EventKinds, []string{"worker_finished", "worker_started"}) ||
		req.Timeline.PageCursor == nil || *req.Timeline.PageCursor != "fixture-cursor" || req.Limit == nil || *req.Limit != 4 {
		t.Fatalf("trace exit %d, query %+v, output %s, stderr %s", code, req.Timeline, &out, &stderr)
	}
}
