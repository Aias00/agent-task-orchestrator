package http_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type boardReloadQueries struct {
	ports.TaskQueries
	read func(context.Context, ports.Operation)
}

func (q boardReloadQueries) Trace(ctx context.Context, _ ports.Caller, _ ports.TraceRequest) (ports.TraceView, error) {
	q.read(ctx, ports.OpTrace)
	return ports.TraceView{}, nil
}

func (q boardReloadQueries) List(ctx context.Context, _ ports.Caller, req ports.ListRequest) (ports.TaskList, error) {
	if req.HistoryView != ports.HistoryArchived {
		return ports.TaskList{}, &ports.APIError{Code: ports.ErrUsage}
	}
	q.read(ctx, ports.OpList)
	return ports.TaskList{}, nil
}

func TestBoardReadRejectsConfigReloadDuringQuery(t *testing.T) {
	const taskID = "task-00000000000000000000000000000001"
	const taskPath = "tasks/" + taskID + "/"
	for _, tc := range []struct {
		operation ports.Operation
		path      string
	}{
		{ports.OpTrace, taskPath + "trace"},
		{ports.OpList, "tasks?history_view=archived&limit=20"},
	} {
		t.Run(string(tc.operation), func(t *testing.T) {
			cfg := boardConfig(ports.LocalAuthority)
			cfg.ExecutionBoardActions = false
			configs := auth.NewConfigStore(cfg)
			reload := false
			queries := boardReloadQueries{read: func(ctx context.Context, op ports.Operation) {
				pinned, ok := auth.ConfigFromContext(ctx)
				if op != tc.operation || !ok || pinned.Generation() != 1 {
					t.Fatalf("query %s pinned generation %d", op, pinned.Generation())
				}
				if reload {
					configs.Swap(cfg)
				}
			}}
			svc := &rest.Service{ConfigSource: configs.Current, BasePath: "/local",
				Ops:     catalog.ServerOperations(ports.LocalAuthority, false),
				Gateway: &gateway.Gateway{Backend: gateway.Backend{Queries: queries}}}
			h := svc.NewHandler()
			cookie := boardLogin(t, h, boardMount, cfg.Principals["alice"].Token)
			target := boardAPI + tc.path
			if res := boardRequest(h, http.MethodGet, target, "", nil, nil); res.Code != http.StatusUnauthorized {
				t.Fatalf("read without session: %d %s", res.Code, res.Body)
			}
			if res := boardRequest(h, http.MethodGet, target, "", cookie, nil); res.Code != http.StatusOK {
				t.Fatalf("unchanged configuration: %d %s", res.Code, res.Body)
			}
			reload = true
			res := boardRequest(h, http.MethodGet, target, "", cookie, nil)
			var reply ports.Envelope[json.RawMessage]
			if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || res.Code != http.StatusConflict ||
				reply.OK || reply.Error == nil || reply.Error.Code != ports.ErrStaleRequest || reply.Data != nil {
				t.Fatalf("configuration reloaded during read: %d %s", res.Code, res.Body)
			}
		})
	}
}
