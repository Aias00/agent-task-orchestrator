package application

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type taskNotificationRoutes interface {
	TaskNotificationRoutes(context.Context, ports.PrincipalID, ports.TaskID, string, int) ([]ports.NotificationRoute, error)
}

// SubmissionDestination reports an existing route for the admitted task. It
// leaves subscription creation and delivery attempts to their usual entry points.
func (s BoardNotifications) SubmissionDestination(ctx context.Context, c ports.Caller, task ports.TaskID) (ports.InterventionDelivery, bool) {
	ledger, ok := s.Store.(taskNotificationRoutes)
	if !ok {
		return ports.InterventionDelivery{}, false
	}
	groups := map[ports.TaskID]boardGroupCache{}
	for after := ""; ; {
		routes, err := ledger.TaskNotificationRoutes(ctx, c.Principal, task, after, notificationPageSize)
		if err != nil || len(routes) == 0 {
			return ports.InterventionDelivery{}, false
		}
		for _, route := range routes {
			if route.Root != task || !slices.Contains(route.Events, ports.BoardNoticeBlocked) {
				continue
			}
			card, _, err := s.currentWithGroups(ctx, c, route, groups)
			if err != nil || route.Channel == ports.ChannelCodex && (s.CodexReady == nil || !s.CodexReady(ctx, route.Target)) {
				continue
			}
			reason, err := s.deliveryDelay(ctx, c, route, card, ports.BoardNotice{Kind: ports.BoardNoticeBlocked})
			if err != nil || reason != "" {
				continue
			}
			active, err := s.Store.NotificationRoutesActive(ctx, c.Principal, route.Channel, []string{route.ID})
			if err == nil && active && (s.PolicyCurrent == nil || s.PolicyCurrent(ctx)) {
				return ports.InterventionDelivery{Destination: string(route.Channel), State: ports.NoticeAvailable, RouteID: route.ID}, true
			}
		}
		if len(routes) < notificationPageSize {
			return ports.InterventionDelivery{}, false
		}
		after = routes[len(routes)-1].ID
	}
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
	groups := map[ports.TaskID]boardGroupCache{}
	if card.Kind == ports.ParentTask && s.ParentOrigin != nil && card.Intervention == nil && s.Board != nil {
		group, err := s.Board.Group(ctx, c, card.RootTaskID)
		groups[card.RootTaskID] = boardGroupCache{group: group, err: err}
		if err == nil && group.Root.TaskID == card.TaskID && group.Root.RawStatus == card.RawStatus && !group.Root.StopFence {
			_, binding := boardBlockerIncident(group, group.Root)
			if binding != nil {
				d, err := s.ParentOrigin(ctx, card.RootTaskID, *binding, "", c.Principal)
				if err != nil {
					return nil, err
				}
				if d.Destination != "" {
					result.Deliveries = []ports.InterventionDelivery{d}
				}
			}
		}
	}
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
			if s.Board != nil {
				current, _, err := s.currentWithGroups(ctx, c, route, groups)
				if err != nil || current.RawStatus != card.RawStatus || !ports.Equal(current.RunID, card.RunID) ||
					!ports.Equal(current.Generation, card.Generation) {
					continue
				}
				card.BlockerIncident, card.BlockerBinding = current.BlockerIncident, current.BlockerBinding
				card.LegacyIncident = current.LegacyIncident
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
				if ports.Is(err, ports.ErrNotFound) || err == nil && latest.Revoked {
					break
				}
				if err != nil {
					return nil, err
				}
				// A verified origin is a route in the authority's ledger. Worker
				// snapshots cannot attest to it and may carry the default fallback.
				if route.Channel == ports.ChannelCodex && route.ID == contract.SubmissionRouteID(card.TaskID) {
					d.Destination = "origin_codex"
					result.Deliveries = slices.DeleteFunc(result.Deliveries, func(prior ports.InterventionDelivery) bool {
						return prior.Reason == "NO_ORIGIN_DESTINATION" && prior.RouteID == ""
					})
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
	if ports.Is(err, ports.ErrNotFound) {
		if prior, found, e := s.legacyBoardEffect(ctx, card, nil, event); e != nil {
			return out, e
		} else if found {
			receipt, err = prior, nil
		}
	}
	if err != nil && !ports.Is(err, ports.ErrNotFound) {
		return out, err
	}
	out.At = receipt.UpdatedAt
	switch receipt.State {
	case ports.BoardNoticeSent:
		out.State = ports.NoticeSent
	case ports.BoardNoticeCancelled:
		out.State, out.Reason = ports.NoticeCancelled, receipt.DeliveryIssue
		if receipt.DeliveryIssue == ports.TaskFailureMuted {
			out.State = ports.NoticeMuted
		}
	case ports.BoardNoticeUncertain:
		out.State, out.Reason = ports.NoticeUnknown, "DELIVERY_UNCONFIRMED"
	default:
		delay, err := s.deliveryDelay(ctx, c, route, card, event)
		if err != nil {
			return out, err
		}
		switch {
		case delay == "ORIGIN_PREFERRED" || delay == "WATCHDOG_SAMPLE_STALE" || delay == "SAME_DESTINATION_INCIDENT":
			out.State, out.Reason, out.At = ports.NoticeCancelled, delay, nil
		case delay != "":
			out.State, out.Reason, out.At = ports.NoticeMuted, delay, nil
		case route.Channel == ports.ChannelCodex && card.BlockerBinding != nil && s.CodexReady != nil && !s.CodexReady(ctx, route.Target):
			out.State, out.Reason = ports.NoticeUnsupported, "INVALID_NOTICE_TARGET"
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
		case ports.NoticeCancelled:
			if d.Reason == "SAME_DESTINATION_INCIDENT" {
				n.NextStep = "Inspect the current blocker in the workbench. Delivery for this incident already entered the outbox for this destination."
			}
		}
	}
	if n.NextStep == "" {
		n.NextStep = "Inspect this task in the workbench. For push delivery, bind an authorized notification destination to the task."
	}
}
