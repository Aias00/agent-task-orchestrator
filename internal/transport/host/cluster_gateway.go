package host

import (
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func NewClusterGateway(service cluster.Service, pricing ports.InsightPricing, ingress ports.IngressStore) *gateway.Gateway {
	var notifications application.BoardNotifications
	if authority, ok := service.Authority.(interface {
		BoardNotifications() ports.BoardNotificationStore
	}); ok {
		notifications = application.BoardNotifications{Store: authority.BoardNotifications(), AuthorizeTarget: auth.AuthorizeNotificationTarget, CanDecide: auth.NotificationDecisionGrant(service.Auth), QuestionActor: auth.NotificationQuestionActor, CanReadRoute: auth.NotificationOperatorGrant(service.Auth), DeliveryMute: LayoutFromEnv().boardDeliveryMute(service.Auth)}
	}
	return &gateway.Gateway{Backend: gateway.Backend{
		Commands: service, Queries: service, Health: service, Authorizer: service.Auth,
		Codec: contract.Codec{}, Projector: presentation.New(), Pricing: pricing, Ingress: ingress,
		Board: application.ExecutionBoard{Reader: service}, Notification: notifications,
	}}
}
