package auth

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func AuthorizeNotificationTarget(ctx context.Context, caller ports.Caller, route ports.NotificationRoute) bool {
	p, ok := PrincipalFromContext(ctx)
	if !ok || caller != NetworkCaller(p, ports.OriginREST, p.Authority) ||
		caller.Principal != route.Owner || !p.HasScope(ports.OpBoardNotificationRoute) {
		return false
	}
	if route.Channel == ports.ChannelWorkbenchInbox {
		return p.Personal && route.Target == string(p.Name)
	}
	return slices.Contains(p.NotificationTargets[route.Channel], route.Target)
}

func notificationOperator(ctx context.Context, route ports.NotificationRoute) (Principal, bool) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || route.Channel != ports.ChannelFeishu || p.FeishuOperator == "" {
		return p, ok
	}
	cfg, ok := ConfigFromContext(ctx)
	operator := cfg.Principals[p.FeishuOperator]
	return operator, ok && !p.Personal && !p.Scopes[ports.ScopeHuman] && operator.Personal &&
		operator.Authority == p.Authority && slices.Contains(operator.NotificationTargets[ports.ChannelFeishu], route.Target)
}

func NotificationQuestionActor(ctx context.Context, route ports.NotificationRoute) (context.Context, ports.Caller, bool) {
	p, ok := notificationOperator(ctx, route)
	if !ok || route.Channel != ports.ChannelFeishu || p.Name == route.Owner {
		return ctx, ports.Caller{}, false
	}
	return WithPrincipal(ctx, p), NetworkCaller(p, ports.OriginREST, p.Authority), true
}

func NotificationOperatorGrant(a ports.Authorizer) func(context.Context, ports.Caller, ports.NotificationRoute) bool {
	return func(ctx context.Context, caller ports.Caller, route ports.NotificationRoute) bool {
		operator, ok := notificationOperator(ctx, route)
		if !ok {
			return false
		}
		if operator.Name == caller.Principal {
			return true
		}
		return notificationTaskGrant(ctx, a, operator, route.Root, ports.OpStatus) &&
			(route.Root == route.Task || notificationTaskGrant(ctx, a, operator, route.Task, ports.OpStatus))
	}
}

func NotificationDecisionGrant(a ports.Authorizer) func(context.Context, ports.Caller, ports.NotificationRoute, ports.TaskID, ports.Operation) bool {
	return func(ctx context.Context, _ ports.Caller, route ports.NotificationRoute, task ports.TaskID, op ports.Operation) bool {
		p, ok := notificationOperator(ctx, route)
		return ok && notificationTaskGrant(ctx, a, p, task, op)
	}
}

func notificationTaskGrant(ctx context.Context, a ports.Authorizer, p Principal, task ports.TaskID, op ports.Operation) bool {
	if a == nil || !p.HasScope(op) {
		return false
	}
	_, err := a.Authorize(WithPrincipal(ctx, p), ports.AuthorityRequest{
		Caller: NetworkCaller(p, ports.OriginREST, p.Authority), Operation: op, Task: &ports.TaskTarget{TaskID: task},
	})
	return err == nil
}

// The same generation fence applies to notification and evidence projections.
type policySourceKey struct{}

// WithNotificationConfig lets delivery recheck policy after reading task evidence.
func WithNotificationConfig(ctx context.Context, current func() Config) context.Context {
	return WithPolicySource(ctx, current)
}

// WithPolicySource makes the current server policy available at response time.
func WithPolicySource(ctx context.Context, current func() Config) context.Context {
	return context.WithValue(ctx, policySourceKey{}, current)
}

func NotificationPolicyCurrent(ctx context.Context) bool { return PolicyCurrent(ctx) }

// PolicyCurrent rejects a response assembled across policy generations.
func PolicyCurrent(ctx context.Context) bool {
	current, ok := ctx.Value(policySourceKey{}).(func() Config)
	pinned, pinnedOK := ConfigFromContext(ctx)
	return !ok || pinnedOK && pinned.Generation() == current().Generation()
}
