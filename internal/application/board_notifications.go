package application

import (
	"context"
	"net/url"
	"regexp"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var (
	codexNotificationTarget   = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	feishuNotificationTarget  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}/cli_[A-Za-z0-9_-]{1,128}/(oc|ou)_[A-Za-z0-9_-]{1,128}$`)
	feishuNotificationReceipt = regexp.MustCompile(`^om_[A-Za-z0-9_-]{1,128}$`)
)

func ValidNotificationTarget(channel ports.NotificationChannel, target string) bool {
	switch channel {
	case ports.ChannelCodex:
		return codexNotificationTarget.MatchString(target)
	case ports.ChannelFeishu:
		return feishuNotificationTarget.MatchString(target)
	case ports.ChannelWorkbenchInbox:
		return contract.ValidAlias(target)
	default:
		return false
	}
}

type BoardNotifications struct {
	Store ports.BoardNotificationStore
	Board ExecutionBoard
	// AuthorizeTarget checks the authenticated caller's current enrollment for
	// this exact destination. Task visibility is independently checked via Board.
	AuthorizeTarget func(context.Context, ports.Caller, ports.NotificationRoute) bool
	CanDecide       func(context.Context, ports.Caller, ports.TaskID, ports.Operation) bool
	// PolicyCurrent detects a configuration reload during a task read.
	PolicyCurrent func(context.Context) bool
}

type BoardNoticeReceiptPage struct {
	Deliveries []ports.BoardNotice `json:"deliveries"`
	Next       string              `json:"next_cursor,omitempty"`
}

type NotificationRoutePage struct {
	Routes []ports.NotificationRoute `json:"routes"`
	Next   string                    `json:"next_cursor,omitempty"`
}

func (s BoardNotifications) Subscribe(ctx context.Context, c ports.Caller, key ports.RequestKey, route ports.NotificationRoute) (ports.NotificationRoute, error) {
	if route.Root == "" {
		route.Root = route.Task
	}
	if !contract.ValidRequestKey(string(key)) || !contract.ValidID(string(route.Task), "task") ||
		!contract.ValidID(string(route.Root), "task") || !ValidNotificationTarget(route.Channel, route.Target) ||
		len(route.Events) == 0 || len(route.Events) > 5 {
		return ports.NotificationRoute{}, contract.Error(ports.ErrUsage, nil)
	}
	route.Owner = c.Principal
	route.Events = slices.Clone(route.Events)
	slices.Sort(route.Events)
	for i, event := range route.Events {
		switch event {
		case ports.BoardNoticeQuestion, ports.BoardNoticeAcceptance, ports.BoardNoticeBlocked, ports.BoardNoticeCompleted, ports.BoardNoticeStopped:
		default:
			return ports.NotificationRoute{}, contract.Error(ports.ErrUsage, nil)
		}
		if i > 0 && event == route.Events[i-1] {
			return ports.NotificationRoute{}, contract.Error(ports.ErrUsage, nil)
		}
	}
	digest, err := contract.Digest([]any{c.Authority, c.Principal, key})
	if err != nil {
		return ports.NotificationRoute{}, err
	}
	route.ID, route.Revoked = string(digest), false
	card, final, err := s.current(ctx, c, route)
	if err != nil {
		return ports.NotificationRoute{}, err
	}
	saved, err := s.Store.PutNotificationRoute(ctx, route)
	if err != nil {
		return ports.NotificationRoute{}, err
	}
	if saved.ID != route.ID || saved.Root != route.Root || saved.Task != route.Task || saved.Channel != route.Channel ||
		saved.Target != route.Target || !slices.Equal(saved.Events, route.Events) {
		return ports.NotificationRoute{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	if !saved.Revoked {
		_, err = s.materialize(ctx, c, saved, card, final)
	}
	return saved, err
}

func (s BoardNotifications) Revoke(ctx context.Context, c ports.Caller, routeID string) error {
	if !contract.ValidSHA(ports.SHA256(routeID)) {
		return contract.Error(ports.ErrUsage, nil)
	}
	if s.Store == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	ok, err := s.Store.RevokeNotificationRoute(ctx, c.Principal, routeID)
	if err == nil && !ok {
		err = contract.Error(ports.ErrNotFound, nil)
	}
	return err
}

func (s BoardNotifications) Routes(ctx context.Context, c ports.Caller, channel ports.NotificationChannel, after string) (NotificationRoutePage, error) {
	out := NotificationRoutePage{Routes: []ports.NotificationRoute{}}
	switch channel {
	case ports.ChannelFeishu, ports.ChannelCodex, ports.ChannelWorkbenchInbox:
	default:
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if after != "" && !contract.ValidSHA(ports.SHA256(after)) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if s.Store == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	const pageSize = 50
	routes, err := s.Store.NotificationRoutes(ctx, c.Principal, channel, after, pageSize+1)
	if err != nil {
		return out, err
	}
	if len(routes) > pageSize {
		out.Next, routes = routes[pageSize-1].ID, routes[:pageSize]
	}
	for _, route := range routes {
		if _, _, err := s.current(ctx, c, route); err == nil {
			out.Routes = append(out.Routes, route)
		} else if !record.Is(err, ports.ErrNotFound) && !record.Is(err, ports.ErrForbidden) {
			return out, err
		}
	}
	return out, nil
}

func (s BoardNotifications) Pending(ctx context.Context, c ports.Caller, routeID string) ([]ports.BoardNotice, error) {
	route, err := s.owned(ctx, c, routeID)
	if err != nil {
		return nil, err
	}
	card, final, err := s.current(ctx, c, route)
	if err != nil {
		return nil, err
	}
	return s.materialize(ctx, c, route, card, final)
}

func (s BoardNotifications) Receipts(ctx context.Context, c ports.Caller, routeID string, state ports.BoardNoticeState, after string) (BoardNoticeReceiptPage, error) {
	out := BoardNoticeReceiptPage{Deliveries: []ports.BoardNotice{}}
	if state != ports.BoardNoticeUncertain && state != ports.BoardNoticeSent ||
		after != "" && !contract.ValidSHA(ports.SHA256(after)) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	route, err := s.owned(ctx, c, routeID)
	if err != nil {
		return out, err
	}
	if _, _, err := s.current(ctx, c, route); err != nil {
		return out, err
	}
	const pageSize = 50
	notices, err := s.Store.BoardNoticeReceipts(ctx, routeID, state, after, pageSize+1)
	if err != nil {
		return out, err
	}
	if len(notices) > pageSize {
		out.Next, notices = notices[pageSize-1].ID, notices[:pageSize]
	}
	for _, n := range notices {
		if s.canDisclose(ctx, c, n) {
			out.Deliveries = append(out.Deliveries, n)
		}
	}
	return out, nil
}

func (s BoardNotifications) canDisclose(ctx context.Context, caller ports.Caller, n ports.BoardNotice) bool {
	switch n.Kind {
	case ports.BoardNoticeQuestion:
		return s.CanDecide != nil && s.CanDecide(ctx, caller, n.TaskID, ports.OpAnswer)
	case ports.BoardNoticeAcceptance:
		return s.CanDecide != nil && s.CanDecide(ctx, caller, n.TaskID, ports.OpAccept)
	default:
		return true
	}
}

func (s BoardNotifications) Receipt(ctx context.Context, c ports.Caller, routeID, id string) (ports.BoardNotice, error) {
	route, notice, err := s.delivery(ctx, c, routeID, id)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	card, final, err := s.current(ctx, c, route)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if !s.canDisclose(ctx, c, notice) {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	if notice.State == ports.BoardNoticePending {
		current, err := currentBoardNotice(route, card, final, notice)
		if err != nil {
			return ports.BoardNotice{}, err
		}
		if !current {
			return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
		}
	}
	return notice, nil
}

func (s BoardNotifications) Begin(ctx context.Context, c ports.Caller, channel ports.NotificationChannel, routeID, id string) (ports.BoardNotice, error) {
	route, notice, err := s.delivery(ctx, c, routeID, id)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if (channel != ports.ChannelCodex && channel != ports.ChannelFeishu) || route.Channel != channel {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	card, final, err := s.current(ctx, c, route)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if !s.canDisclose(ctx, c, notice) {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	if notice.State != ports.BoardNoticePending {
		return ports.BoardNotice{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	current, err := currentBoardNotice(route, card, final, notice)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if !current {
		return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	next := notice
	next.Attempt, err = contract.NewID("claim")
	if err != nil {
		return ports.BoardNotice{}, err
	}
	next.State = ports.BoardNoticeUncertain
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	ok, err := s.Store.AdvanceBoardNotice(ctx, notice, next)
	if err == nil && !ok {
		err = contract.Error(ports.ErrRequestConflict, nil)
	}
	if err != nil {
		return ports.BoardNotice{}, err
	}
	return next, nil
}

func (s BoardNotifications) Confirm(ctx context.Context, c ports.Caller, channel ports.NotificationChannel, routeID, id, attempt, message string) (ports.BoardNotice, error) {
	if !contract.ValidID(attempt, "claim") ||
		!(channel == ports.ChannelFeishu && feishuNotificationReceipt.MatchString(message) ||
			channel == ports.ChannelCodex && codexNotificationTarget.MatchString(message)) {
		return ports.BoardNotice{}, contract.Error(ports.ErrUsage, nil)
	}
	route, notice, err := s.delivery(ctx, c, routeID, id)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if route.Channel != channel {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	// A route can be revoked while the channel is returning an already
	// issued send. Its matching receipt still settles the durable attempt.
	route.Revoked = false
	if _, _, err := s.current(ctx, c, route); err != nil {
		return ports.BoardNotice{}, err
	}
	if !s.canDisclose(ctx, c, notice) {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	if notice.Attempt != attempt {
		return ports.BoardNotice{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	if notice.State == ports.BoardNoticeSent && notice.Receipt == message {
		return notice, nil
	}
	if notice.State != ports.BoardNoticeUncertain {
		return ports.BoardNotice{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	next := notice
	next.State, next.Receipt = ports.BoardNoticeSent, message
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	ok, err := s.Store.AdvanceBoardNotice(ctx, notice, next)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if ok {
		return next, nil
	}
	saved, err := s.Store.BoardNotice(ctx, routeID, id)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if saved.State == ports.BoardNoticeSent && saved.Attempt == attempt && saved.Receipt == message {
		return saved, nil
	}
	return ports.BoardNotice{}, contract.Error(ports.ErrRequestConflict, nil)
}

func (s BoardNotifications) owned(ctx context.Context, c ports.Caller, id string) (ports.NotificationRoute, error) {
	if !contract.ValidSHA(ports.SHA256(id)) {
		return ports.NotificationRoute{}, contract.Error(ports.ErrUsage, nil)
	}
	if s.Store == nil {
		return ports.NotificationRoute{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	route, err := s.Store.NotificationRoute(ctx, id)
	if err == nil && route.Owner != c.Principal {
		return ports.NotificationRoute{}, contract.Error(ports.ErrNotFound, nil)
	}
	return route, err
}

func (s BoardNotifications) delivery(ctx context.Context, c ports.Caller, routeID, id string) (ports.NotificationRoute, ports.BoardNotice, error) {
	if !contract.ValidSHA(ports.SHA256(id)) {
		return ports.NotificationRoute{}, ports.BoardNotice{}, contract.Error(ports.ErrUsage, nil)
	}
	route, err := s.owned(ctx, c, routeID)
	if err != nil {
		return ports.NotificationRoute{}, ports.BoardNotice{}, err
	}
	notice, err := s.Store.BoardNotice(ctx, routeID, id)
	return route, notice, err
}

func (s BoardNotifications) current(ctx context.Context, c ports.Caller, route ports.NotificationRoute) (ports.ExecutionCard, *ports.ExecutionCard, error) {
	var out ports.ExecutionCard
	if s.Store == nil || s.AuthorizeTarget == nil {
		return out, nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if route.Revoked || !s.AuthorizeTarget(ctx, c, route) {
		return out, nil, contract.Error(ports.ErrNotFound, nil)
	}
	group, err := s.Board.Group(ctx, c, route.Root)
	if err != nil {
		return out, nil, err
	}
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return out, nil, contract.Error(ports.ErrStaleRequest, nil)
	}
	if group.Root.TaskID == route.Task {
		return group.Root, group.FinalAcceptance, nil
	}
	if group.FinalAcceptance != nil && group.FinalAcceptance.TaskID == route.Task {
		return *group.FinalAcceptance, nil, nil
	}
	for _, member := range group.Members {
		if member.TaskID == route.Task {
			return member, nil, nil
		}
	}
	return out, nil, contract.Error(ports.ErrNotFound, nil)
}

func (s BoardNotifications) materialize(ctx context.Context, c ports.Caller, route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard) ([]ports.BoardNotice, error) {
	pending := []ports.BoardNotice{}
	events, sendable, err := boardNoticeEvents(route, card, final)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		if !s.canDisclose(ctx, c, event) {
			continue
		}
		entry, err := s.Store.PutBoardNotice(ctx, event)
		if err != nil {
			return nil, err
		}
		if sendable && entry.State == ports.BoardNoticePending {
			pending = append(pending, entry)
		}
	}
	return pending, nil
}

func currentBoardNotice(route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard, notice ports.BoardNotice) (bool, error) {
	events, sendable, err := boardNoticeEvents(route, card, final)
	return sendable && slices.ContainsFunc(events, func(event ports.BoardNotice) bool { return event.ID == notice.ID }), err
}

func boardNoticeEvents(route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard) ([]ports.BoardNotice, bool, error) {
	events := []ports.BoardNotice{}
	add := func(kind ports.BoardNoticeKind, occurrence string) {
		if !slices.Contains(route.Events, kind) {
			return
		}
		event := ports.BoardNotice{RouteID: route.ID, Kind: kind, ExecutionBinding: card.ExecutionBinding, OccurrenceID: occurrence}
		params := url.Values{"task_id": {string(card.TaskID)}}
		if route.Root != card.TaskID {
			params.Set("root_task_id", string(route.Root))
		}
		event.Path = "/workbench/board"
		if kind == ports.BoardNoticeAcceptance {
			event.Path = "/workbench"
		}
		if occurrence != "" {
			params.Set("occurrence_id", occurrence)
		}
		event.Path += "?" + params.Encode()
		if kind == ports.BoardNoticeCompleted || kind == ports.BoardNoticeAcceptance {
			if contract.ValidProduct(card.ProductID) {
				event.ProductID = card.ProductID
			}
			if card.Kind == ports.ParentTask && final != nil {
				event.Settlement = &ports.ExecutionProductBinding{ExecutionBinding: final.ExecutionBinding}
				if contract.ValidProduct(final.ProductID) {
					event.ProductID = final.ProductID
					event.Settlement.ProductID = final.ProductID
				}
			}
		}
		if kind == ports.BoardNoticeBlocked {
			event.Responsible = card.Responsible
			if contract.ValidToken(string(card.Reason)) {
				event.Reason = card.Reason
			}
		}
		events = append(events, event)
	}
	for _, question := range card.Questions {
		if question.OccurrenceID != "" {
			add(ports.BoardNoticeQuestion, question.OccurrenceID)
		}
	}
	switch card.DisplayPhase {
	case ports.PhaseNotifying, ports.PhasePassed:
		if card.Kind != ports.ParentTask || final != nil && final.DisplayPhase == ports.PhasePassed {
			add(ports.BoardNoticeCompleted, "")
		}
	case ports.PhaseStopped:
		add(ports.BoardNoticeStopped, "")
	case ports.PhaseBlocked:
		add(ports.BoardNoticeBlocked, "")
	case ports.PhaseAwaitingAcceptance:
		add(ports.BoardNoticeAcceptance, "")
	}
	for i := range events {
		event := &events[i]
		// The parent completion uses the final settlement binding even during
		// notifying so that release at completed preserves the same dedupe key.
		binding := event.ExecutionBinding
		if event.Kind == ports.BoardNoticeCompleted && card.Kind == ports.ParentTask && final != nil {
			binding = final.ExecutionBinding
		}
		revision := ""
		if event.Kind != ports.BoardNoticeCompleted && event.Kind != ports.BoardNoticeQuestion && card.PhaseSince != nil {
			revision = card.PhaseSince.UTC().String()
		}
		digest, err := contract.Digest([]any{route.ID, event.Kind, binding.TaskID, binding.RunID, binding.Generation, event.ProductID, event.OccurrenceID, event.Reason, revision})
		if err != nil {
			return nil, false, err
		}
		event.ID = string(digest)

	}
	return events, card.DisplayPhase != ports.PhaseNotifying, nil
}
