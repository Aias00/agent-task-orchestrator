package http_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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

func (q boardReloadQueries) Diff(ctx context.Context, _ ports.Caller, _ ports.DiffRequest) (ports.DiffView, error) {
	q.read(ctx, ports.OpDiff)
	return ports.DiffView{}, nil
}

func (q boardReloadQueries) Reviews(ctx context.Context, _ ports.Caller, _ ports.ReviewsRequest) (ports.ReviewPage, error) {
	q.read(ctx, ports.OpReviews)
	return ports.ReviewPage{}, nil
}

func (q boardReloadQueries) ActionItems(ctx context.Context, _ ports.Caller, _ ports.ActionItemsRequest) (ports.ActionItemsPage, error) {
	q.read(ctx, ports.OpActionItems)
	return ports.ActionItemsPage{}, nil
}

func (q boardReloadQueries) TaskGoal(ctx context.Context, _ ports.Caller, id ports.TaskID) (ports.TaskGoalView, error) {
	q.read(ctx, ports.OpTaskGoal)
	return ports.TaskGoalView{Task: id}, nil
}

func (q boardReloadQueries) List(ctx context.Context, _ ports.Caller, req ports.ListRequest) (ports.TaskList, error) {
	if req.HistoryView != ports.HistoryArchived {
		return ports.TaskList{}, &ports.APIError{Code: ports.ErrUsage}
	}
	q.read(ctx, ports.OpList)
	return ports.TaskList{}, nil
}

func (q boardReloadQueries) TaskBrief(ctx context.Context, _ ports.Caller, req ports.TaskBriefRequest) (ports.TaskBrief, error) {
	if !req.Expand {
		return ports.TaskBrief{}, &ports.APIError{Code: ports.ErrUsage}
	}
	q.read(ctx, ports.OpTaskBrief)
	return ports.TaskBrief{}, nil
}

func (q boardReloadQueries) TaskChanges(ctx context.Context, _ ports.Caller, req ports.TaskChangesRequest) (ports.TaskChanges, error) {
	if req.Since != "0" || req.Limit != 20 {
		return ports.TaskChanges{}, &ports.APIError{Code: ports.ErrUsage}
	}
	q.read(ctx, ports.OpTaskChanges)
	return ports.TaskChanges{}, nil
}

func (q boardReloadQueries) TaskEvent(ctx context.Context, _ ports.Caller, req ports.TaskEventRequest) (ports.LifecycleEntry, error) {
	if req.Event != "dag:"+string(req.Task)+":1" {
		return ports.LifecycleEntry{}, &ports.APIError{Code: ports.ErrUsage}
	}
	q.read(ctx, ports.OpTaskEvent)
	return ports.LifecycleEntry{}, nil
}

func TestBoardReadRejectsConfigReloadDuringQuery(t *testing.T) {
	const taskID = "task-00000000000000000000000000000001"
	const taskPath = "tasks/" + taskID + "/"
	for _, tc := range []struct {
		operation ports.Operation
		path      string
	}{
		{ports.OpTrace, taskPath + "trace"},
		{ports.OpTaskGoal, taskPath + "goal"},
		{ports.OpTaskBrief, "brief?expand=true"},
		{ports.OpTaskChanges, taskPath + "changes?since=0&limit=20"},
		{ports.OpTaskEvent, taskPath + "events/dag:" + taskID + ":1"},
		{ports.OpList, "tasks?history_view=archived&limit=20"},
		{ports.OpDiff, taskPath + "diff"},
		{ports.OpReviews, taskPath + "reviews"},
		{ports.OpActionItems, "action-items"},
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
