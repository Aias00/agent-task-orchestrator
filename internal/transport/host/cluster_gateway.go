package host

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func NewClusterGateway(service cluster.Service, pricing ports.InsightPricing, ingress ports.IngressStore) *gateway.Gateway {
	var notifications application.BoardNotifications
	layout := LayoutFromEnv()
	if authority, ok := service.Authority.(interface {
		BoardNotifications() ports.BoardNotificationStore
	}); ok {
		notifications = application.BoardNotifications{Store: authority.BoardNotifications(), AuthorizeTarget: auth.AuthorizeNotificationTarget, CanDecide: auth.NotificationDecisionGrant(service.Auth), QuestionActor: auth.NotificationQuestionActor, CanReadRoute: auth.NotificationOperatorGrant(service.Auth), DeliveryMute: layout.boardDeliveryMute(service.Auth)}
		notifications.CodexReady = layout.codexRouteReady
		notifications.OriginCompletionPolicy = layout.originCompletionPolicy(service.Auth)
		notifications.PolicyCurrent = auth.NotificationPolicyCurrent
		if ledger, ok := service.Authority.(interface {
			ParentBlockerDelivery(context.Context, ports.TaskID, ports.ExecutionBinding, string, ports.PrincipalID) (ports.InterventionDelivery, error)
		}); ok {
			notifications.ParentOrigin = ledger.ParentBlockerDelivery
		}
	}
	var defaultNode ports.NodeID
	if service.LocalSite != nil {
		defaultNode = service.LocalSite.Binding.Node
	}
	var resolveLink func(context.Context, string, ports.TaskID) (ports.TaskID, bool, error)
	if links, ok := service.Authority.(interface {
		ResolveMigrationLink(context.Context, string, ports.TaskID) (ports.TaskID, bool, error)
	}); ok {
		resolveLink = links.ResolveMigrationLink
	}
	return &gateway.Gateway{Backend: gateway.Backend{
		DefaultNode:     defaultNode,
		ResolveTaskLink: resolveLink,
		Commands:        service, Queries: service, Health: service, Authorizer: service.Auth,
		Codec: contract.Codec{}, Projector: presentation.New(), Pricing: pricing, Ingress: ingress,
		Board: application.ExecutionBoard{Reader: service}, Notification: notifications,
		OriginPolicy:     layout.submissionOriginPolicy,
		SubmissionOrigin: submissionOriginLookup(service.Authority, notifications.Store),
	}}
}

func submissionOriginLookup(authority ports.ControllerAuthority, ledger ports.BoardNotificationStore) func(context.Context, ports.TaskBinding) (ports.SubmissionOrigin, error) {
	return func(ctx context.Context, task ports.TaskBinding) (ports.SubmissionOrigin, error) {
		empty := ports.SubmissionOrigin{}
		var original ports.NotificationRoute
		if task.Kind == ports.ParentTask {
			p, err := authority.Parent(ctx, task.ID)
			if err != nil {
				return empty, err
			}
			origin := record.ParentSubmissionOrigin(p)
			if origin.Kind != "codex" || origin.SessionID == nil {
				return origin, nil
			}
			// Older workflows retained the original delivery address in the
			// checkpoint before submission subscriptions were introduced.
			original = ports.NotificationRoute{Root: p.Task.ID, Task: p.Task.ID, Owner: p.Task.Owner,
				Channel: ports.ChannelCodex, Target: strings.ToLower(*origin.SessionID)}
		} else if task.Kind != ports.StandaloneTask {
			return empty, nil
		}
		route := original
		if ledger != nil {
			saved, err := ledger.NotificationRoute(ctx, contract.SubmissionRouteID(task.ID))
			switch {
			case err == nil:
				route = saved
			case !ports.Is(err, ports.ErrNotFound):
				return empty, err
			}
		}
		if route.Root != task.ID || route.Task != task.ID || route.Channel != ports.ChannelCodex || route.Revoked || route.Target == "" ||
			task.Kind == ports.ParentTask && (route.Owner != original.Owner || route.Target != original.Target) {
			return empty, nil
		}
		// Check current destination permissions, including on admission replay.
		if p, ok := auth.PrincipalFromContext(ctx); ok {
			operator := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
			if !auth.NotificationPolicyCurrent(ctx) || !auth.AuthorizeNotificationTarget(ctx, operator, route) {
				return empty, nil
			}
		} else if route.Owner != auth.LocalCaller().Principal {
			return empty, nil
		}
		return ports.SubmissionOrigin{Kind: "codex", SessionID: &route.Target}, nil
	}
}
