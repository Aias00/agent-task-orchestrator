package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type taskNotificationRoutes interface {
	TaskNotificationRoutes(context.Context, ports.PrincipalID, ports.TaskID, string, int) ([]ports.NotificationRoute, error)
}

// Intervention reads receipts only for the caller's current routes and the
// current event ID. The workbench fallback is independent of push delivery.
func (s BoardNotifications) Intervention(ctx context.Context, c ports.Caller, card ports.ExecutionCard) (*ports.InterventionNotice, error) {
	out := card.Intervention
	if out == nil {
		if card.DisplayPhase != ports.PhaseBlocked {
			return nil, nil
		}
		event := ports.BoardNoticeBlocked
		if card.RawStatus == "failed" || card.RawStatus == "invalidated" {
			event = ports.BoardNoticeFailed
		}
		out = &ports.InterventionNotice{ExecutionBinding: card.ExecutionBinding, Event: event, Reason: card.Reason,
			Deliveries: []ports.InterventionDelivery{{Destination: "workbench", State: ports.NoticeUnsupported, Reason: "NO_ORIGIN_DESTINATION"}}}
	}
	result := *out
	result.Deliveries = append([]ports.InterventionDelivery{}, out.Deliveries...)
	ledger, ok := s.Store.(taskNotificationRoutes)
	if !ok || s.AuthorizeTarget == nil {
		setInterventionNextStep(&result)
		return &result, nil
	}
	for after := ""; ; {
		routes, err := ledger.TaskNotificationRoutes(ctx, c.Principal, card.TaskID, after, notificationPageSize)
		if err != nil {
			return nil, err
		}
		for _, route := range routes {
			if route.Root != card.RootTaskID || !s.AuthorizeTarget(ctx, c, route) ||
				s.CanReadRoute != nil && !s.CanReadRoute(ctx, c, route) {
				continue
			}
			events, _, err := boardNoticeEvents(route, card, nil)
			if err != nil {
				return nil, err
			}
			for _, event := range events {
				if event.Kind != result.Event {
					continue
				}
				d, err := s.interventionDelivery(ctx, c, route, card, event)
				if err != nil {
					return nil, err
				}
				latest, err := s.owned(ctx, c, route.ID)
				if record.Is(err, ports.ErrNotFound) || err == nil && latest.Revoked {
					break
				}
				if err != nil {
					return nil, err
				}
				result.Deliveries = append(result.Deliveries, d)
			}
		}
		if len(routes) < notificationPageSize {
			break
		}
		after = routes[len(routes)-1].ID
	}
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return out, nil
	}
	setInterventionNextStep(&result)
	return &result, nil
}

func (s BoardNotifications) interventionDelivery(ctx context.Context, c ports.Caller, route ports.NotificationRoute,
	card ports.ExecutionCard, event ports.BoardNotice) (ports.InterventionDelivery, error) {
	out := ports.InterventionDelivery{Destination: string(route.Channel), RouteID: route.ID}
	receipt, err := s.Store.BoardNotice(ctx, route.ID, event.ID)
	if err != nil && !record.Is(err, ports.ErrNotFound) {
		return out, err
	}
	out.At = receipt.UpdatedAt
	switch receipt.State {
	case ports.BoardNoticeSent:
		out.State = ports.NoticeSent
	case ports.BoardNoticeUncertain:
		out.State, out.Reason = ports.NoticeUnknown, "DELIVERY_UNCONFIRMED"
	default:
		delay, err := s.deliveryDelay(ctx, c, route, card, event)
		if err != nil {
			return out, err
		}
		switch {
		case delay == "ORIGIN_PREFERRED" || delay == "WATCHDOG_SAMPLE_STALE":
			out.State, out.Reason, out.At = ports.NoticeCancelled, delay, nil
		case delay != "":
			out.State, out.Reason, out.At = ports.NoticeMuted, delay, nil
		case receipt.DeliveryIssue != "":
			out.State, out.Reason = ports.NoticeUnsupported, receipt.DeliveryIssue
		case receipt.State == ports.BoardNoticePending && route.Channel == ports.ChannelWorkbenchInbox:
			out.State = ports.NoticeAvailable
		case receipt.State == ports.BoardNoticePending:
			out.State = ports.NoticePending
		default:
			out.State, out.Reason = ports.NoticeUnqueued, "NOTICE_NOT_QUEUED"
		}
	}
	return out, nil
}

func setInterventionNextStep(n *ports.InterventionNotice) {
	for _, d := range n.Deliveries {
		switch d.State {
		case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeAvailable:
			n.NextStep = ""
			return
		case ports.NoticeMuted:
			n.NextStep = "Inspect this task in the workbench. Check the notification policy for this repository."
			switch d.Reason {
			case ports.TaskFailureMuted:
				n.NextStep = "Inspect this task in the workbench. Check the failure notification policy for this task."
			case ports.NotificationModeSuppressed:
				n.NextStep = "Inspect this task in the workbench. Check the instance notification mode."
			}
		case ports.NoticeUnqueued:
			if d.Reason == "AWAITING_OBSERVER" {
				n.NextStep = "Check the execution host Observer. The originating session is selected for this event."
			}
		}
	}
	if n.NextStep == "" {
		n.NextStep = "Inspect this task in the workbench. For push delivery, bind an authorized notification destination to the task."
	}
}
