package application

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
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
	Board ports.ExecutionBoardService
	// AuthorizeTarget checks the authenticated caller's current enrollment for
	// this exact destination. Task visibility is independently checked via Board.
	AuthorizeTarget func(context.Context, ports.Caller, ports.NotificationRoute) bool
	CanDecide       func(context.Context, ports.Caller, ports.NotificationRoute, ports.TaskID, ports.Operation) bool
	QuestionActor   func(context.Context, ports.NotificationRoute) (context.Context, ports.Caller, bool)
	CanReadRoute    func(context.Context, ports.Caller, ports.NotificationRoute) bool
	// PolicyCurrent detects a configuration reload during a task read.
	PolicyCurrent func(context.Context) bool
	DeliveryMute  func(context.Context, ports.Caller, ports.TaskID, ports.BoardNoticeKind) (ports.ErrorCode, error)
	// OriginCompletionPolicy applies to automatic standalone completion
	// pushes. Explicit subscriptions and unresolved human gates do not age out.
	OriginCompletionPolicy  func(context.Context, ports.Caller, ports.TaskID) (ports.RepoKey, time.Duration, error)
	StallCurrent            func(context.Context, *time.Time) bool
	ParentOrigin            func(context.Context, ports.TaskID, ports.ExecutionBinding, string, ports.PrincipalID) (ports.InterventionDelivery, error)
	CodexReady              func(context.Context, string) bool
	ReadCompletionOutcome   func(context.Context, ports.ExecutionBinding) (ports.NoticeOutcome, error)
	OriginCompletionCovered func(context.Context, ports.ExecutionBinding, string) (bool, error)
	ReadParentOutcome       func(context.Context, ports.TaskID, ports.ExecutionProductBinding) (ports.NoticeOutcome, error)
	ParentResultCovered     func(context.Context, ports.TaskID, ports.ExecutionProductBinding, ports.BoardNoticeKind, string) (bool, error)
}

var _ ports.BoardNotificationService = BoardNotifications{}
var _ ports.BoardNotificationConfigurator = BoardNotifications{}

// ConfigureBoard returns a request-scoped notification service with the
// current board projection and policy hooks installed by the composition root.
func (s BoardNotifications) ConfigureBoard(board ports.ExecutionBoardService, policy func(context.Context) bool) ports.BoardNotificationService {
	s.Board = board
	s.PolicyCurrent = policy
	return s
}

type BoardNoticeReceiptPage = ports.BoardNoticeReceiptPage

const notificationPageSize = 50

func (s BoardNotifications) Subscribe(ctx context.Context, c ports.Caller, key ports.RequestKey, route ports.NotificationRoute) (ports.NotificationRoute, error) {
	if route.Root == "" {
		route.Root = route.Task
	}
	if !contract.ValidRequestKey(string(key)) || !contract.ValidID(string(route.Task), "task") ||
		!contract.ValidID(string(route.Root), "task") || !ValidNotificationTarget(route.Channel, route.Target) ||
		len(route.Events) == 0 || len(route.Events) > 7 {
		return ports.NotificationRoute{}, contract.Error(ports.ErrUsage, nil)
	}
	route.Owner = c.Principal
	route.Events = slices.Clone(route.Events)
	slices.Sort(route.Events)
	for i, event := range route.Events {
		switch event {
		case ports.BoardNoticeQuestion, ports.BoardNoticeAcceptance, ports.BoardNoticeBlocked, ports.BoardNoticeCompleted, ports.BoardNoticeStopped, ports.BoardNoticeFailed, ports.BoardNoticeStalled:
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

func (s BoardNotifications) Routes(ctx context.Context, c ports.Caller, channel ports.NotificationChannel, after string) (ports.NotificationRoutePage, error) {
	out := ports.NotificationRoutePage{Routes: []ports.NotificationRoute{}}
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
	selected := make([]ports.NotificationRoute, 0, notificationPageSize+1)
	firstPassGroups := map[ports.TaskID]boardGroupCache{}
	for len(selected) <= notificationPageSize {
		routes, err := s.Store.NotificationRoutes(ctx, c.Principal, channel, after, notificationPageSize+1)
		if err != nil {
			return out, err
		}
		for _, route := range routes {
			if _, _, err := s.currentWithGroups(ctx, c, route, firstPassGroups); err != nil {
				if ports.Is(err, ports.ErrNotFound) || ports.Is(err, ports.ErrForbidden) {
					continue
				}
				return out, err
			}
			selected = append(selected, route)
			if len(selected) > notificationPageSize {
				break
			}
		}
		if len(routes) < notificationPageSize+1 {
			break
		}
		after = routes[len(routes)-1].ID
	}
	// Recheck authorization for the whole selection, including the lookahead.
	ids := make([]string, len(selected))
	recheckGroups := map[ports.TaskID]boardGroupCache{}
	for i, route := range selected {
		saved, err := s.owned(ctx, c, route.ID)
		if err == nil {
			if saved.Channel != channel {
				return out, contract.Error(ports.ErrStaleRequest, nil)
			}
			_, _, err = s.currentWithGroups(ctx, c, saved, recheckGroups)
		}
		if ports.Is(err, ports.ErrNotFound) || ports.Is(err, ports.ErrForbidden) {
			return out, contract.Error(ports.ErrStaleRequest, nil)
		}
		if err != nil {
			return out, err
		}
		selected[i] = saved
		ids[i] = saved.ID
	}
	// Authorization can overlap a revocation. Verify all IDs in one ledger
	// snapshot after the callbacks have finished.
	if len(ids) > 0 {
		active, err := s.Store.NotificationRoutesActive(ctx, c.Principal, channel, ids)
		if err != nil {
			return out, err
		}
		if !active {
			return out, contract.Error(ports.ErrStaleRequest, nil)
		}
	}
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return out, contract.Error(ports.ErrStaleRequest, nil)
	}
	out.Routes = selected[:min(len(selected), notificationPageSize)]
	if len(selected) > notificationPageSize {
		out.Next = out.Routes[notificationPageSize-1].ID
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
	empty := BoardNoticeReceiptPage{Deliveries: []ports.BoardNotice{}}
	if state != ports.BoardNoticeUncertain && state != ports.BoardNoticeSent ||
		after != "" && !contract.ValidSHA(ports.SHA256(after)) {
		return empty, contract.Error(ports.ErrUsage, nil)
	}
	route, err := s.owned(ctx, c, routeID)
	if err != nil {
		return empty, err
	}
	if _, _, err := s.current(ctx, c, route); err != nil {
		return empty, err
	}
	selected := make([]ports.BoardNotice, 0, notificationPageSize+1)
	for len(selected) <= notificationPageSize {
		notices, err := s.Store.BoardNoticeReceipts(ctx, routeID, state, after, notificationPageSize+1)
		if err != nil {
			return empty, err
		}
		for _, n := range notices {
			if !s.canDisclose(ctx, c, route, n) {
				continue
			}
			selected = append(selected, n)
			if len(selected) > notificationPageSize {
				break
			}
		}
		if len(notices) < notificationPageSize+1 {
			break
		}
		after = notices[len(notices)-1].ID
	}
	// Revocation leaves historical receipts in the outbox and can occur
	// between batches without a configuration reload.
	route, err = s.owned(ctx, c, routeID)
	if err != nil {
		return empty, err
	}
	if _, _, err := s.current(ctx, c, route); err != nil {
		return empty, err
	}
	for _, n := range selected {
		if !s.canDisclose(ctx, c, route, n) {
			return empty, contract.Error(ports.ErrStaleRequest, nil)
		}
	}
	// A decision callback may overlap route revocation.
	saved, err := s.owned(ctx, c, routeID)
	if err != nil {
		return empty, err
	}
	if saved.Revoked {
		return empty, contract.Error(ports.ErrNotFound, nil)
	}
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return empty, contract.Error(ports.ErrStaleRequest, nil)
	}
	out := BoardNoticeReceiptPage{Deliveries: selected[:min(len(selected), notificationPageSize)]}
	if len(selected) > notificationPageSize {
		out.Next = out.Deliveries[notificationPageSize-1].ID
	}
	return out, nil
}

func (s BoardNotifications) canDisclose(ctx context.Context, caller ports.Caller, route ports.NotificationRoute, n ports.BoardNotice) bool {
	switch n.Kind {
	case ports.BoardNoticeQuestion:
		return s.CanDecide != nil && s.CanDecide(ctx, caller, route, n.TaskID, ports.OpAnswer)
	case ports.BoardNoticeAcceptance:
		return s.CanDecide != nil && s.CanDecide(ctx, caller, route, n.TaskID, ports.OpAccept)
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
	if !s.canDisclose(ctx, c, route, notice) {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	if notice.State == ports.BoardNoticePending {
		current, err := s.currentBoardNotice(ctx, c, route, card, final, notice)
		if err != nil {
			return ports.BoardNotice{}, err
		}
		if current == nil {
			return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
		}
		notice.Summary, notice.InvalidSummary = current.Summary, false
		notice.Outcome, notice.OutcomeChanged = current.Outcome, current.OutcomeChanged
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
	if !s.canDisclose(ctx, c, route, notice) {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	if notice.State != ports.BoardNoticePending {
		return ports.BoardNotice{}, contract.Error(ports.ErrRequestConflict, nil)
	}
	current, err := s.currentBoardNotice(ctx, c, route, card, final, notice)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if current == nil {
		return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	next := notice
	// Old pending rows may predate incident correlation. Bind at send intent
	// using the current view, then require the same binding at verification.
	next.Incident, next.Summary = current.Incident, current.Summary
	next.Outcome, next.OutcomeChanged = current.Outcome, current.OutcomeChanged
	next.InvalidSummary = false
	next.Attempt, err = contract.NewID("claim")
	if err != nil {
		return ports.BoardNotice{}, err
	}
	next.State = ports.BoardNoticeUncertain
	next.UpdatedAt = new(time.Now().UTC())
	if next.DeliveryIssue != ports.CompletionExpired {
		next.DeliveryIssue = ""
	}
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

// VerifyFeishuAttempt rechecks the occurrence and run immediately before the
// channel crosses the network boundary. Reading a historical receipt alone
// does not grant permission to send.
func (s BoardNotifications) VerifyFeishuAttempt(ctx context.Context, c ports.Caller, routeID, id, attempt string) (ports.BoardNotice, error) {
	return s.VerifyAttempt(ctx, c, ports.ChannelFeishu, routeID, id, attempt)
}

func (s BoardNotifications) VerifyAttempt(ctx context.Context, c ports.Caller, channel ports.NotificationChannel, routeID, id, attempt string) (ports.BoardNotice, error) {
	route, notice, err := s.delivery(ctx, c, routeID, id)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if route.Channel != channel || !contract.ValidID(attempt, "claim") ||
		notice.State != ports.BoardNoticeUncertain || notice.Attempt != attempt {
		return ports.BoardNotice{}, contract.Error(ports.ErrNotFound, nil)
	}
	card, final, err := s.current(ctx, c, route)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	current, err := s.currentBoardNotice(ctx, c, route, card, final, notice)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if current == nil || !s.canDisclose(ctx, c, route, notice) || s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	lastRoute, err := s.owned(ctx, c, routeID)
	if err != nil {
		return ports.BoardNotice{}, err
	}
	if lastRoute.Revoked || s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return ports.BoardNotice{}, contract.Error(ports.ErrStaleRequest, nil)
	}
	return notice, nil
}

func (s BoardNotifications) UnavailableCodexDestination(ctx context.Context, c ports.Caller, routeID, id string) error {
	notice, err := s.Receipt(ctx, c, routeID, id)
	if err != nil || notice.State != ports.BoardNoticePending || notice.DeliveryIssue == "INVALID_NOTICE_TARGET" || notice.DeliveryIssue == ports.CompletionExpired {
		return err
	}
	next := notice
	next.DeliveryIssue, next.UpdatedAt = "INVALID_NOTICE_TARGET", new(time.Now().UTC())
	_, err = s.Store.AdvanceBoardNotice(ctx, notice, next)
	return err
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
	if !s.canDisclose(ctx, c, route, notice) {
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
	next.UpdatedAt = new(time.Now().UTC())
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

type boardGroupCache struct {
	group ports.ExecutionBoardGroup
	err   error
}

func (s BoardNotifications) current(ctx context.Context, c ports.Caller, route ports.NotificationRoute) (ports.ExecutionCard, *ports.ExecutionCard, error) {
	return s.currentWithGroups(ctx, c, route, nil)
}

func (s BoardNotifications) currentWithGroups(ctx context.Context, c ports.Caller, route ports.NotificationRoute, cache map[ports.TaskID]boardGroupCache) (ports.ExecutionCard, *ports.ExecutionCard, error) {
	var out ports.ExecutionCard
	if s.Store == nil || s.AuthorizeTarget == nil {
		return out, nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if route.Revoked || !s.AuthorizeTarget(ctx, c, route) || s.CanReadRoute != nil && !s.CanReadRoute(ctx, c, route) {
		return out, nil, contract.Error(ports.ErrNotFound, nil)
	}
	var group ports.ExecutionBoardGroup
	var err error
	if cache != nil {
		if entry, ok := cache[route.Root]; ok {
			group, err = entry.group, entry.err
		} else {
			group, err = s.Board.Group(ctx, c, route.Root)
			cache[route.Root] = boardGroupCache{group: group, err: err}
		}
	} else {
		group, err = s.Board.Group(ctx, c, route.Root)
	}
	if err != nil {
		return out, nil, err
	}
	var operatorGroup *ports.ExecutionBoardGroup
	// Every delegated delivery, including passive state changes and prior
	// receipts, requires the operator's current project visibility.
	if s.QuestionActor != nil {
		if otherCtx, actor, delegated := s.QuestionActor(ctx, route); delegated {
			other, err := s.Board.Group(otherCtx, actor, route.Root)
			if err != nil {
				return out, nil, err
			}
			operatorGroup = &other
		}
	}
	if s.PolicyCurrent != nil && !s.PolicyCurrent(ctx) {
		return out, nil, contract.Error(ports.ErrStaleRequest, nil)
	}
	card, final, ok := notificationCard(group, route.Task)
	if !ok {
		return out, nil, contract.Error(ports.ErrNotFound, nil)
	}
	if s.ReadCompletionOutcome != nil && card.Kind == ports.StandaloneTask && !card.StopFence &&
		(card.DisplayPhase == ports.PhasePassed || card.DisplayPhase == ports.PhaseAwaitingAcceptance ||
			card.DisplayPhase == ports.PhaseUnknown && card.NoticeOutcome.Manual == ports.NoticeStepUnverified) &&
		(slices.Contains(route.Events, ports.BoardNoticeCompleted) || slices.Contains(route.Events, ports.BoardNoticeAcceptance)) {
		o, err := s.ReadCompletionOutcome(ctx, card.ExecutionBinding)
		if err != nil {
			return out, nil, err
		}
		if o.Stage != "" && o.Product == "" && o.Manual == ports.NoticeStepUnverified {
			// A mismatched publication has no decision target. Do not fall
			// back to the board's generic acceptance prompt.
			card.NoticeOutcome, card.ProductID = o, ""
			card.DisplayPhase = ports.PhasePassed
		} else if o.Stage != "" && (card.ProductID == "" || card.ProductID == o.Product) {
			card.NoticeOutcome, card.ProductID = o, o.Product
			// Refresh the original acceptance route even when its decision
			// is closed and the current receipt needs verification.
			if (o.Manual == ports.NoticeStepPending || o.Manual == ports.NoticeStepUnverified) && contract.ValidProduct(o.Product) {
				card.DisplayPhase = ports.PhaseAwaitingAcceptance
			} else if o.Manual == ports.NoticeStepPassed {
				card.DisplayPhase = ports.PhasePassed
			}
		}
	}
	if s.ReadParentOutcome != nil && card.Kind == ports.ParentTask && final != nil && !card.StopFence &&
		(card.DisplayPhase == ports.PhasePassed || card.DisplayPhase == ports.PhaseNotifying) && slices.Contains(route.Events, ports.BoardNoticeCompleted) {
		o, err := s.ReadParentOutcome(ctx, card.TaskID, ports.ExecutionProductBinding{ExecutionBinding: final.ExecutionBinding, ProductID: final.ProductID})
		if err != nil {
			return out, nil, err
		}
		if o.Stage != "" {
			copy := *final
			copy.NoticeOutcome = o
			final = &copy
		}
	}
	card.BlockerIncident, card.BlockerBinding = boardBlockerIncident(group, card)
	card.LegacyIncident, _ = blockerIncident(group, card, true)
	// boardBlockerIncident already checked member visibility and its current
	// run and generation. Never search the group by reason alone.
	if card.BlockerIncident != "" && card.BlockerBinding != nil && card.BlockerBinding.TaskID != card.TaskID {
		member, _, ok := notificationCard(group, card.BlockerBinding.TaskID)
		if ok && member.RawReason == card.RawReason {
			card.NoticeEvidence = member.NoticeEvidence
		}
	}
	if operatorGroup != nil {
		other, _, visible := notificationCard(*operatorGroup, route.Task)
		if !visible || !ports.Equal(card.RunID, other.RunID) || !ports.Equal(card.Generation, other.Generation) {
			return out, nil, contract.Error(ports.ErrNotFound, nil)
		}
		if slices.Contains(route.Events, ports.BoardNoticeQuestion) || slices.Contains(route.Events, ports.BoardNoticeAcceptance) {
			card.Questions = other.Questions
		}
	}
	return card, final, nil
}

func boardBlockerIncident(group ports.ExecutionBoardGroup, card ports.ExecutionCard) (ports.SHA256, *ports.ExecutionBinding) {
	return blockerIncident(group, card, false)
}

func blockerIncident(group ports.ExecutionBoardGroup, card ports.ExecutionCard, legacy bool) (ports.SHA256, *ports.ExecutionBinding) {
	if card.DisplayPhase != ports.PhaseBlocked || card.StopFence || card.RootTaskID == "" {
		return "", nil
	}
	if card.Kind == ports.ParentTask {
		// Use the authoritative checkpoint association only when the same
		// member and execution are visible to this subscription.
		binding := card.BlockingMember
		if binding == nil {
			return "", &card.ExecutionBinding
		}
		member, _, ok := notificationCard(group, binding.TaskID)
		if !ok || member.DisplayPhase != ports.PhaseBlocked || member.StopFence ||
			!ports.Equal(member.RunID, binding.RunID) || !ports.Equal(member.Generation, binding.Generation) {
			return "", nil
		}
		card = member
	}
	if card.TaskID == "" {
		return "", nil
	}
	// PhaseSince is the persisted transition boundary for repeated preparation
	// failures that have neither a run nor a generation change.
	if card.Kind == ports.StandaloneTask {
		if card.RunID == nil {
			return "", nil
		}
		facts := []any{card.TaskID, card.RunID, card.RawStatus, card.RawReason}
		if !legacy {
			facts = blockerIncidentFacts(card, facts)
		}
		incident, _ := contract.Digest(facts)
		return incident, nil
	}
	if card.Generation == nil || card.ControlEpoch == nil {
		return "", nil
	}
	parts := []any{card.RootTaskID, card.TaskID, card.RunID, card.Generation, card.ControlEpoch, card.RawStatus, card.RawReason}
	if card.RunID == nil && card.PhaseSince != nil {
		parts = append(parts, card.PhaseSince.UTC().Format(time.RFC3339Nano))
	}
	if !legacy {
		parts = blockerIncidentFacts(card, parts)
	}
	incident, _ := contract.Digest(parts)
	return incident, &card.ExecutionBinding
}

func blockerIncidentFacts(card ports.ExecutionCard, occurrence []any) []any {
	opened := ""
	if card.PhaseSince != nil {
		opened = card.PhaseSince.UTC().Format(time.RFC3339Nano)
	}
	return append(occurrence, notice.BlockerSignal(card.RawReason, card.NoticeEvidence), card.Responsible, opened)
}

func notificationCard(group ports.ExecutionBoardGroup, id ports.TaskID) (ports.ExecutionCard, *ports.ExecutionCard, bool) {
	if group.Root.TaskID == id {
		return group.Root, group.FinalAcceptance, true
	}
	if group.FinalAcceptance != nil && group.FinalAcceptance.TaskID == id {
		return *group.FinalAcceptance, nil, true
	}
	for _, member := range group.Members {
		if member.TaskID == id {
			return member, nil, true
		}
	}
	return ports.ExecutionCard{}, nil, false
}

func (s BoardNotifications) materialize(ctx context.Context, c ports.Caller, route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard) ([]ports.BoardNotice, error) {
	pending := []ports.BoardNotice{}
	events, sendable, err := s.currentNoticeEvents(ctx, route, card, final)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		if !s.canDisclose(ctx, c, route, event) {
			continue
		}
		if _, legacy, err := s.legacyBoardEffect(ctx, card, final, event); err != nil {
			return nil, err
		} else if legacy {
			continue
		}
		entry, err := s.Store.PutBoardNotice(ctx, event)
		if err != nil {
			return nil, err
		}
		if !sendable {
			continue
		}
		if entry.State == ports.BoardNoticeCancelled && entry.DeliveryIssue == ports.CompletionExpired {
			entry, err = s.Store.BoardNotice(ctx, route.ID, contract.ExpirySummaryID(entry.ID))
			if err != nil {
				return nil, err
			}
		}
		if entry.State != ports.BoardNoticePending {
			continue
		}
		if s.originCompletion(route, card, entry) && entry.SummaryOf == "" {
			_, ttl, err := s.OriginCompletionPolicy(ctx, c, card.TaskID)
			if err != nil {
				return nil, err
			}
			if entry.DeliveryIssue == ports.CompletionExpired || completionDue(entry, card, ttl) {
				// This durable disposition survives queue contention, mute and
				// an interruption before summary delivery. Never extend its age.
				expired := entry
				expired.State, expired.DeliveryIssue = ports.BoardNoticeCancelled, ports.CompletionExpired
				changed, err := s.Store.AdvanceBoardNotice(ctx, entry, expired)
				if err != nil {
					return nil, err
				}
				if !changed {
					continue
				}
				entry, err = s.Store.BoardNotice(ctx, route.ID, contract.ExpirySummaryID(entry.ID))
				if err != nil {
					return nil, err
				}
			}
		}
		delay, err := s.deliveryDelay(ctx, c, route, card, event)
		if err != nil {
			return nil, err
		}
		if delay == "" {
			entry.Summary = event.Summary
			entry.InvalidSummary = false
			entry.Outcome, entry.OutcomeChanged, entry.Incident = event.Outcome, event.OutcomeChanged, event.Incident
			pending = append(pending, entry)
		}
	}
	return pending, nil
}

func (s BoardNotifications) originCompletion(route ports.NotificationRoute, card ports.ExecutionCard, n ports.BoardNotice) bool {
	return s.OriginCompletionPolicy != nil && n.Kind == ports.BoardNoticeCompleted && card.Kind == ports.StandaloneTask &&
		route.Channel == ports.ChannelCodex && route.ID == contract.SubmissionRouteID(card.TaskID)
}

func completionDue(n ports.BoardNotice, card ports.ExecutionCard, ttl time.Duration) bool {
	if ttl <= 0 {
		ttl = ports.DefaultCompletionTTL
	}
	at := n.UpdatedAt
	if card.PhaseSince != nil && (at == nil || card.PhaseSince.Before(*at)) {
		at = card.PhaseSince
	}
	return at != nil && !at.IsZero() && !time.Now().Before(at.Add(ttl))
}

func (s BoardNotifications) currentBoardNotice(ctx context.Context, c ports.Caller, route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard, notice ports.BoardNotice) (*ports.BoardNotice, error) {
	events, sendable, err := s.currentNoticeEvents(ctx, route, card, final)
	if err != nil || !sendable {
		return nil, err
	}
	for _, event := range events {
		if notice.SummaryOf != "" && notice.SummaryOf == event.ID && notice.DeliveryIssue == ports.CompletionExpired && s.originCompletion(route, card, notice) {
			event.ID = contract.ExpirySummaryID(event.ID)
		}
		matches := event.ID == notice.ID && (notice.State == ports.BoardNoticePending || event.Incident == notice.Incident)
		if !matches && notice.State != ports.BoardNoticePending && card.LegacyIncident != "" && notice.Incident == card.LegacyIncident {
			legacy, _ := boardNoticeID(card, final, event, false)
			matches = legacy == notice.ID
			if matches {
				event.ID = notice.ID
			}
		}
		if matches {
			// A send intent with a summary is tied to that exact projection.
			// Older attempts have no summary and keep their original binding.
			if notice.State != ports.BoardNoticePending && (notice.InvalidSummary || notice.Summary != "" && notice.Summary != event.Summary ||
				notice.Outcome != nil && !ports.Equal(notice.Outcome, event.Outcome) || notice.OutcomeChanged != event.OutcomeChanged) {
				return nil, nil
			}
			if s.originCompletion(route, card, notice) && notice.DeliveryIssue != ports.CompletionExpired {
				_, ttl, err := s.OriginCompletionPolicy(ctx, c, card.TaskID)
				if err != nil || completionDue(notice, card, ttl) {
					return nil, err
				}
			}
			delay, err := s.deliveryDelay(ctx, c, route, card, event)
			if delay != "" || err != nil {
				return nil, err
			}
			return &event, nil
		}
	}
	return nil, nil
}

func (s BoardNotifications) currentNoticeEvents(ctx context.Context, route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard) ([]ports.BoardNotice, bool, error) {
	events, sendable, err := boardNoticeEvents(route, card, final)
	if err != nil || !sendable {
		return events, sendable, err
	}
	for i := range events {
		event := &events[i]
		if (event.Kind != ports.BoardNoticeCompleted && event.Kind != ports.BoardNoticeAcceptance) || event.Outcome == nil || event.Outcome.Update == 0 {
			continue
		}
		previous, err := s.Store.BoardNotice(ctx, event.RouteID, event.ID)
		if err != nil && !ports.Is(err, ports.ErrNotFound) {
			return nil, false, err
		}
		// Retain already crossed intents from before delivery updates acquired
		// their own ID. A pending legacy row cannot reserve a later outcome.
		if (previous.State == ports.BoardNoticeSent || previous.State == ports.BoardNoticeUncertain) &&
			previous.Outcome != nil && previous.Outcome.Update == event.Outcome.Update {
			continue
		}
		event.OutcomeChanged = true
		facts := []any{"delivery", event.TaskID, event.RunID, event.Generation, event.ProductID, event.Outcome.Update}
		// A decision can close without a new landing or remote observation.
		// Keep the original identity for the prompt and non-manual deliveries.
		if event.Kind == ports.BoardNoticeCompleted && event.Outcome.Manual == ports.NoticeStepPassed {
			event.PriorDeliveryIncident, err = contract.Digest(facts)
			if err != nil {
				return nil, false, err
			}
			event.Incident = event.PriorDeliveryIncident
			oldID, err := boardNoticeID(card, final, *event, true)
			if err != nil {
				return nil, false, err
			}
			old, err := s.Store.BoardNotice(ctx, event.RouteID, oldID)
			if err != nil && !ports.Is(err, ports.ErrNotFound) {
				return nil, false, err
			}
			if old.State == ports.BoardNoticeSent || old.State == ports.BoardNoticeUncertain {
				event.ID = oldID
				continue
			}
			facts = append(facts, event.Kind)
		}
		event.Incident, err = contract.Digest(facts)
		if err != nil {
			return nil, false, err
		}
		event.ID, err = boardNoticeID(card, final, *event, true)
		if err != nil {
			return nil, false, err
		}
	}
	return events, sendable, nil
}

func (s BoardNotifications) deliveryDelay(ctx context.Context, c ports.Caller, route ports.NotificationRoute, card ports.ExecutionCard, event ports.BoardNotice) (ports.ErrorCode, error) {
	if event.Kind == ports.BoardNoticeStalled && s.StallCurrent != nil &&
		(card.Intervention == nil || !s.StallCurrent(ctx, card.Intervention.ObservedAt)) {
		return "WATCHDOG_SAMPLE_STALE", nil
	}
	if route.Channel == ports.ChannelWorkbenchInbox {
		return "", nil
	}
	if route.Channel == ports.ChannelCodex && card.Kind == ports.StandaloneTask && s.OriginCompletionCovered != nil &&
		(event.Kind == ports.BoardNoticeCompleted || event.Kind == ports.BoardNoticeAcceptance) {
		covered, err := s.OriginCompletionCovered(ctx, event.ExecutionBinding, route.Target)
		if covered || err != nil {
			return "ORIGIN_PREFERRED", err
		}
	}
	if route.Channel == ports.ChannelCodex && s.ParentResultCovered != nil {
		var binding *ports.ExecutionProductBinding
		switch {
		case card.Kind == ports.ParentTask && event.Kind == ports.BoardNoticeCompleted:
			binding = event.Settlement
		case (card.Kind == ports.ChildTask || card.Kind == ports.FinalTask) && event.Kind == ports.BoardNoticeAcceptance:
			binding = &ports.ExecutionProductBinding{ExecutionBinding: event.ExecutionBinding, ProductID: event.ProductID}
		}
		if binding != nil {
			covered, err := s.ParentResultCovered(ctx, route.Root, *binding, event.Kind, route.Target)
			if covered || err != nil {
				return "ORIGIN_PREFERRED", err
			}
		}
	}
	intervention := event.Kind == ports.BoardNoticeBlocked || event.Kind == ports.BoardNoticeFailed || event.Kind == ports.BoardNoticeStalled
	budget := reviewBudgetEvent(card, event)
	if s.DeliveryMute != nil {
		if reason, err := s.DeliveryMute(ctx, c, card.TaskID, event.Kind); reason != "" || err != nil {
			return reason, err
		}
	}
	if card.BlockerBinding != nil && card.BlockerBinding.TaskID != card.TaskID && s.DeliveryMute != nil && intervention {
		if reason, err := s.DeliveryMute(ctx, c, card.BlockerBinding.TaskID, event.Kind); reason != "" || err != nil {
			return reason, err
		}
	}
	origin := card.BlockerBinding
	if (event.Kind == ports.BoardNoticeQuestion && !budget || event.Kind == ports.BoardNoticeAcceptance) && card.Kind != ports.StandaloneTask {
		origin = &card.ExecutionBinding
		if event.Settlement != nil {
			origin = &event.Settlement.ExecutionBinding
		}
	}
	if s.ParentOrigin != nil && route.Channel == ports.ChannelCodex && origin != nil &&
		(event.Kind == ports.BoardNoticeBlocked || event.Kind == ports.BoardNoticeQuestion || event.Kind == ports.BoardNoticeAcceptance) {
		d, err := s.ParentOrigin(ctx, route.Root, *origin, route.Target, c.Principal)
		if err != nil {
			return "", err
		}
		switch d.State {
		case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown:
			return "ORIGIN_PREFERRED", nil
		case ports.NoticeMuted:
			return "ORIGIN_MUTED", nil
		}
	}
	if ledger, ok := s.Store.(interface {
		BoardIncidentClaimed(context.Context, ports.NotificationRoute, ports.BoardNotice) (bool, error)
	}); ok && event.Incident != "" {
		claimed, err := ledger.BoardIncidentClaimed(ctx, route, event)
		if claimed || err != nil {
			return "SAME_DESTINATION_INCIDENT", err
		}
		if card.LegacyIncident != "" && card.LegacyIncident != event.Incident {
			old := event
			old.Incident = card.LegacyIncident
			// A retained legacy intent has no facts digest. Preserve the
			// prior destination claim for its original run/checkpoint.
			claimed, err = ledger.BoardIncidentClaimed(ctx, route, old)
			if claimed || err != nil {
				return "SAME_DESTINATION_INCIDENT", err
			}
		}
	}
	if intervention || route.Channel == ports.ChannelCodex && budget {
		if n := card.Intervention; n != nil && (n.Event == event.Kind || budget && n.Event == ports.BoardNoticeBlocked) {
			for _, d := range n.Deliveries {
				if d.Destination != "origin_codex" {
					continue
				}
				switch d.State {
				case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown:
					return "ORIGIN_PREFERRED", nil
				case ports.NoticeMuted:
					return d.Reason, nil
				}
				if d.Reason == "AWAITING_OBSERVER" {
					return "ORIGIN_PREFERRED", nil
				}
			}
		}
	}
	return "", nil
}

// Preserve the shared blocker identity for parent/member and review-budget
// routes. Other occurrences share a destination claim across subscriptions,
// including replacements of a route with an uncertain send.
func occurrenceIncident(card ports.ExecutionCard, event ports.BoardNotice) ports.SHA256 {
	if card.BlockerIncident != "" && (event.Kind == ports.BoardNoticeBlocked || event.Kind == ports.BoardNoticeFailed || reviewBudgetEvent(card, event)) {
		return card.BlockerIncident
	}
	binding := event.ExecutionBinding
	if event.Settlement != nil {
		binding = event.Settlement.ExecutionBinding
	}
	incident, _ := contract.Digest([]any{event.Kind, binding.TaskID, binding.RunID, binding.Generation,
		event.ProductID, event.OccurrenceID, event.Reason})
	return incident
}

func reviewBudgetEvent(card ports.ExecutionCard, event ports.BoardNotice) bool {
	if event.Kind != ports.BoardNoticeQuestion || card.DisplayPhase != ports.PhaseBlocked || card.RunID == nil {
		return false
	}
	for _, q := range card.Questions {
		if q.ReviewBudget && q.OccurrenceID != "" && q.OccurrenceID == event.OccurrenceID {
			return true
		}
	}
	return false
}

func routedSummary(card ports.ExecutionCard, event ports.BoardNotice) string {
	reason := event.Reason
	if reviewBudgetEvent(card, event) {
		reason = "REVIEW_CHANGES_REQUESTED"
	}
	if event.Kind == ports.BoardNoticeBlocked && card.RawStatus == "integration_conflict" && reason == "" {
		reason = "INTEGRATION_CONFLICT"
	}
	facts := card.NoticeEvidence
	if event.Kind == ports.BoardNoticeAcceptance && (card.ChecksPassedAt == nil || card.ChecksPassedAt.IsZero() ||
		card.ProductID == "" || card.ProductID != event.ProductID) {
		facts.Checks = ""
	}
	if event.Kind == ports.BoardNoticeQuestion {
		for _, q := range card.Questions {
			if q.OccurrenceID != "" && q.OccurrenceID == event.OccurrenceID {
				facts.Decision = q.Topic
				break
			}
		}
	}
	return notice.RouteSummary(event.Kind, reason, facts)
}

func actionableOutcomeSummary(card ports.ExecutionCard, final *ports.ExecutionCard, n *ports.BoardNotice) string {
	o := card.NoticeOutcome
	if card.Kind == ports.ParentTask && final != nil && n.Kind == ports.BoardNoticeCompleted {
		o = final.NoticeOutcome
		o.Stage = ports.NoticeParentPassed
	}
	if o.Stage == "" {
		return routedSummary(card, *n)
	}
	o.Product = n.ProductID
	n.Outcome = &o
	return notice.Outcome(o)
}

func boardNoticeEvents(route ports.NotificationRoute, card ports.ExecutionCard, final *ports.ExecutionCard) ([]ports.BoardNotice, bool, error) {
	events := []ports.BoardNotice{}
	add := func(kind ports.BoardNoticeKind, occurrence string) {
		if !slices.Contains(route.Events, kind) {
			return
		}
		if card.StopFence && (kind == ports.BoardNoticeBlocked || kind == ports.BoardNoticeFailed ||
			kind == ports.BoardNoticeQuestion || kind == ports.BoardNoticeAcceptance || kind == ports.BoardNoticeStalled) {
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
		if occurrence != "" && kind != ports.BoardNoticeStalled {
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
		if kind == ports.BoardNoticeBlocked || kind == ports.BoardNoticeFailed {
			event.Responsible = card.Responsible
			if contract.ValidToken(string(card.Reason)) {
				event.Reason = card.Reason
			}
		}
		event.Summary = routedSummary(card, event)
		if kind == ports.BoardNoticeCompleted || kind == ports.BoardNoticeAcceptance {
			event.Summary = actionableOutcomeSummary(card, final, &event)
		}
		event.Incident = occurrenceIncident(card, event)
		events = append(events, event)
	}
	for _, question := range card.Questions {
		// Settlement can expose the question before the scheduler records
		// the member blocker. Its incident key and origin binding are needed
		// even for a question-only route on the first poll.
		if question.ReviewBudget && (card.Kind == ports.ChildTask || card.Kind == ports.FinalTask) && card.BlockerIncident == "" {
			continue
		}
		if question.OccurrenceID != "" {
			add(ports.BoardNoticeQuestion, question.OccurrenceID)
		}
	}
	if n := card.Intervention; n != nil && n.Event == ports.BoardNoticeStalled && contract.ValidID(n.Occurrence, "alert") &&
		card.RunID != nil && contract.ValidID(string(*card.RunID), "run") && n.TaskID == card.TaskID &&
		ports.Equal(n.RunID, card.RunID) && ports.Equal(n.Generation, card.Generation) {
		add(ports.BoardNoticeStalled, n.Occurrence)
	}
	switch card.DisplayPhase {
	case ports.PhaseNotifying, ports.PhasePassed:
		if card.Kind != ports.ParentTask || final != nil && final.DisplayPhase == ports.PhasePassed {
			add(ports.BoardNoticeCompleted, "")
		}
	case ports.PhaseStopped:
		add(ports.BoardNoticeStopped, "")
	case ports.PhaseBlocked:
		if card.RawStatus == "failed" || card.RawStatus == "invalidated" {
			add(ports.BoardNoticeFailed, "")
		} else {
			add(ports.BoardNoticeBlocked, "")
		}
	case ports.PhaseAwaitingAcceptance:
		if card.Kind != ports.ParentTask || final != nil && final.DisplayPhase == ports.PhaseAwaitingAcceptance {
			add(ports.BoardNoticeAcceptance, "")
		}
	}
	for i := range events {
		event := &events[i]
		id, err := boardNoticeID(card, final, *event, true)
		if err != nil {
			return nil, false, err
		}
		event.ID = id
	}
	return events, card.DisplayPhase != ports.PhaseNotifying, nil
}

func boardNoticeID(card ports.ExecutionCard, final *ports.ExecutionCard, event ports.BoardNotice, signal bool) (string, error) {
	// Parent completion keeps the final settlement binding while notifying.
	binding := event.ExecutionBinding
	if event.Kind == ports.BoardNoticeCompleted && card.Kind == ports.ParentTask && final != nil {
		binding = final.ExecutionBinding
	}
	revision := ""
	if event.Kind != ports.BoardNoticeCompleted && event.Kind != ports.BoardNoticeQuestion && event.Kind != ports.BoardNoticeStalled && card.PhaseSince != nil {
		revision = card.PhaseSince.UTC().String()
	}
	identity := []any{event.RouteID, event.Kind, binding.TaskID, binding.RunID, binding.Generation, event.ProductID, event.OccurrenceID, event.Reason, revision}
	if signal && event.Incident != "" && (event.Kind == ports.BoardNoticeBlocked || event.Kind == ports.BoardNoticeFailed) {
		identity = append(identity, event.Incident)
	}
	if event.OutcomeChanged {
		identity = append(identity, event.Incident)
	}
	digest, err := contract.Digest(identity)
	return string(digest), err
}

func (s BoardNotifications) legacyBoardEffect(ctx context.Context, card ports.ExecutionCard, final *ports.ExecutionCard, event ports.BoardNotice) (ports.BoardNotice, bool, error) {
	if event.Incident == "" || event.Kind != ports.BoardNoticeBlocked && event.Kind != ports.BoardNoticeFailed {
		return ports.BoardNotice{}, false, nil
	}
	id, err := boardNoticeID(card, final, event, false)
	if err != nil || id == event.ID {
		return ports.BoardNotice{}, false, err
	}
	old, err := s.Store.BoardNotice(ctx, event.RouteID, id)
	if ports.Is(err, ports.ErrNotFound) {
		return ports.BoardNotice{}, false, nil
	}
	return old, old.State == ports.BoardNoticeSent || old.State == ports.BoardNoticeUncertain, err
}
