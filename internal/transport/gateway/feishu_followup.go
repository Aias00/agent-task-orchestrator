package gateway

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func (g *Gateway) feishuAccess(ctx context.Context, caller ports.Caller, args map[string]any) envelope.Result {
	p, verified := auth.PrincipalFromContext(ctx)
	cfg, configured := auth.ConfigFromContext(ctx)
	hidden := envelope.Fail(ports.ErrNotFound, "", nil)
	if !verified || !configured || caller != auth.NetworkCaller(p, ports.OriginREST, p.Authority) ||
		!p.HasScope(ports.OpFeishuAccess) || g.Backend.Authorizer == nil {
		return hidden
	}
	if !notificationFields(args, "task_id", "target", "operation", "repo") {
		return envelope.Fail(ports.ErrUsage, "", nil)
	}
	id, target, operation := notificationArg(args, "task_id"), notificationArg(args, "target"), notificationArg(args, "operation")
	repo := ports.RepoAlias(notificationArg(args, "repo"))
	op := ports.OpStatus
	if operation == "append" {
		op = ports.OpInputAdd
	}
	if (repo != "" && !contract.ValidAlias(string(repo))) || !contract.ValidID(id, "task") || !application.ValidNotificationTarget(ports.ChannelFeishu, target) ||
		(operation != "query" && operation != "append" && operation != "revoke") {
		return envelope.Fail(ports.ErrUsage, "", nil)
	}
	if operation == "revoke" {
		if !p.Personal || !auth.NotificationPolicyCurrent(ctx) {
			return hidden
		}
		return marshalData(ports.FeishuAccess{Operator: p.Name, Task: ports.TaskID(id)})
	}
	operator := p
	actors := []auth.Principal{p}
	var service ports.PrincipalID
	if !p.Personal {
		if p.FeishuOperator == "" || p.Scopes[ports.ScopeHuman] {
			return hidden
		}
		operator, service = cfg.Principals[p.FeishuOperator], p.Name
		actors = append(actors, operator)
	}
	if !operator.Personal || operator.Authority != p.Authority {
		return hidden
	}
	var access ports.FeishuAccess
	for _, actor := range actors {
		if !actor.HasScope(ports.OpStatus) || !actor.HasScope(op) || repo != "" && !actor.Repos[repo] ||
			!slices.Contains(actor.FeishuFollowupTargets, target) {
			return hidden
		}
		scope, err := g.Backend.Authorizer.Authorize(auth.WithPrincipal(ctx, actor), ports.AuthorityRequest{
			Caller: auth.NetworkCaller(actor, ports.OriginREST, actor.Authority), Operation: op,
			Task: &ports.TaskTarget{TaskID: ports.TaskID(id)},
		})
		if err != nil || scope.Task == nil || scope.Task.ID != ports.TaskID(id) ||
			!feishuRepoMatches(cfg, scope.Task.Repository, repo) {
			return hidden
		}
		access = ports.FeishuAccess{Operator: operator.Name, Service: service, Task: scope.Task.ID, Repo: repo}
		if scope.Task.Node != nil {
			access.Node = scope.Task.Node.Node
		}
	}
	if !auth.NotificationPolicyCurrent(ctx) {
		return hidden
	}
	return marshalData(access)
}

func feishuRepoMatches(cfg auth.Config, bound ports.Repository, alias ports.RepoAlias) bool {
	if bound.Alias != "" {
		return bound.Alias == alias
	}
	if alias != "" {
		repo, ok := cfg.Repositories[alias]
		return ok && repo.Key == bound.Key && repo.Root == bound.Root
	}
	// An empty route accepts an unaliased task workspace. A registered
	// repository must be selected explicitly, even if its row stores only paths.
	for _, repo := range cfg.Repositories {
		if repo.Key == bound.Key && repo.Root == bound.Root {
			return false
		}
	}
	return true
}
