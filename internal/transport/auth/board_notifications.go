package auth

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func AuthorizeNotificationTarget(ctx context.Context, caller ports.Caller, route ports.NotificationRoute) bool {
	p, ok := PrincipalFromContext(ctx)
	if !ok || caller != NetworkCaller(p, ports.OriginREST, p.Authority) ||
		caller.Principal != route.Owner || !p.Scopes[ports.ScopeRead] {
		return false
	}
	if route.Channel == ports.ChannelWorkbenchInbox {
		return p.Personal && route.Target == string(p.Name)
	}
	return slices.Contains(p.NotificationTargets[route.Channel], route.Target)
}

func NotificationDecisionGrant(a ports.Authorizer) func(context.Context, ports.Caller, ports.TaskID, ports.Operation) bool {
	return func(ctx context.Context, caller ports.Caller, task ports.TaskID, op ports.Operation) bool {
		p, ok := PrincipalFromContext(ctx)
		if a == nil || !ok || !p.HasScope(op) {
			return false
		}
		_, err := a.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op, Task: &ports.TaskTarget{TaskID: task}})
		return err == nil
	}
}

type notificationConfigKey struct{}

// WithNotificationConfig lets delivery recheck policy after reading task evidence.
func WithNotificationConfig(ctx context.Context, current func() Config) context.Context {
	return context.WithValue(ctx, notificationConfigKey{}, current)
}

func NotificationPolicyCurrent(ctx context.Context) bool {
	current, ok := ctx.Value(notificationConfigKey{}).(func() Config)
	pinned, pinnedOK := ConfigFromContext(ctx)
	return !ok || pinnedOK && pinned.Generation() == current().Generation()
}
