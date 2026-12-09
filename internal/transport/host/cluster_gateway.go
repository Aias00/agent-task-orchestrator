package host

import (
	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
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
		ExecutionBoard: application.ExecutionBoard{Reader: service}, Notifications: notifications,
	}}
}
