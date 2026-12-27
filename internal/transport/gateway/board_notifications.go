package gateway

import (
	"context"
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
)

func (g *Gateway) boardNotifications(ctx context.Context, c ports.Caller, op ports.Operation, args map[string]any) envelope.Result {
	p, verified := auth.PrincipalFromContext(ctx)
	if !verified || c != auth.NetworkCaller(p, ports.OriginREST, p.Authority) || !p.HasScope(op) {
		return envelope.Fail(ports.ErrForbidden, "", nil)
	}
	if op != ports.OpBoardNotificationRead && ingress.Unavailable(ctx) {
		return envelope.Fail(ports.ErrBusy, "", nil)
	}
	s := g.Backend.notificationService()
	if configurable, ok := s.(ports.BoardNotificationConfigurator); ok {
		s = configurable.ConfigureBoard(g.Backend.executionBoardService(), auth.NotificationPolicyCurrent)
	}
	if s == nil {
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	var result any
	var err error
	switch op {
	case ports.OpBoardNotificationRead:
		if notificationFields(args, "route_id", "delivery_id", "attempt_id") {
			result, err = s.VerifyFeishuAttempt(ctx, c, notificationArg(args, "route_id"), notificationArg(args, "delivery_id"), notificationArg(args, "attempt_id"))
		} else if notificationFields(args, "route_id", "delivery_id") && notificationArg(args, "route_id") != "" {
			result, err = s.Receipt(ctx, c, notificationArg(args, "route_id"), notificationArg(args, "delivery_id"))
		} else if notificationFields(args, "route_id", "state") || notificationFields(args, "route_id", "state", "cursor") {
			result, err = s.Receipts(ctx, c, notificationArg(args, "route_id"), ports.BoardNoticeState(notificationArg(args, "state")), notificationArg(args, "cursor"))
		} else if notificationFields(args, "route_id") && notificationArg(args, "route_id") != "" {
			result, err = s.Pending(ctx, c, notificationArg(args, "route_id"))
		} else if notificationFields(args, "channel") || notificationFields(args, "channel", "cursor") {
			result, err = s.Routes(ctx, c, ports.NotificationChannel(notificationArg(args, "channel")), notificationArg(args, "cursor"))
		} else {
			err = contract.Error(ports.ErrUsage, nil)
		}
	case ports.OpBoardNotificationRoute:
		if notificationArg(args, "route_id") != "" && notificationFields(args, "route_id", "action") && notificationArg(args, "action") == "revoke" {
			err = s.Revoke(ctx, c, notificationArg(args, "route_id"))
			break
		}
		raw, ok := args["events"].([]any)
		if !ok {
			err = contract.Error(ports.ErrUsage, nil)
			break
		}
		args = maps.Clone(args)
		delete(args, "events")
		if !notificationFields(args, "request_id", "task_id", "channel", "target") && !notificationFields(args, "request_id", "root_task_id", "task_id", "channel", "target") {
			err = contract.Error(ports.ErrUsage, nil)
			break
		}
		route := ports.NotificationRoute{Root: ports.TaskID(notificationArg(args, "root_task_id")), Task: ports.TaskID(notificationArg(args, "task_id")),
			Channel: ports.NotificationChannel(notificationArg(args, "channel")), Target: notificationArg(args, "target")}
		for _, value := range raw {
			event, ok := value.(string)
			if !ok {
				return envelope.Fail(ports.ErrUsage, "", nil)
			}
			route.Events = append(route.Events, ports.BoardNoticeKind(event))
		}
		result, err = s.Subscribe(ctx, c, ports.RequestKey(notificationArg(args, "request_id")), route)
	case ports.OpBoardNotificationSend:
		route, id := notificationArg(args, "route_id"), notificationArg(args, "delivery_id")
		switch {
		case notificationArg(args, "action") == "begin" && notificationFields(args, "route_id", "delivery_id", "action"):
			result, err = s.Begin(ctx, c, ports.ChannelFeishu, route, id)
		case notificationArg(args, "action") == "confirm" && notificationFields(args, "route_id", "delivery_id", "action", "attempt_id", "receipt_id"):
			result, err = s.Confirm(ctx, c, ports.ChannelFeishu, route, id, notificationArg(args, "attempt_id"), notificationArg(args, "receipt_id"))
		default:
			err = contract.Error(ports.ErrUsage, nil)
		}
	}
	if err != nil {
		return envelope.FromError(err)
	}
	return marshalData(result)
}

func notificationFields(args map[string]any, names ...string) bool {
	if len(args) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := args[name].(string); !ok {
			return false
		}
	}
	return true
}

func notificationArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}
