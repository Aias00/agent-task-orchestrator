package host

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func (l Layout) codexRouteReady(ctx context.Context, target string) bool {
	if (provider.Adapter{}).ResolveExecutable(ports.ProviderCodex) == "" {
		return false
	}
	ok, err := (codexNoticeSender{layout: l}).VerifyTarget(ctx, target)
	return ok && err == nil
}

func (l Layout) originCompletionPolicy(a ports.Authorizer) func(context.Context, ports.Caller, ports.TaskID) (ports.RepoKey, time.Duration, error) {
	return func(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.RepoKey, time.Duration, error) {
		scope, err := a.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: id}})
		if err != nil {
			return "", 0, err
		}
		if scope.Task == nil || scope.Task.Repository.Key == "" {
			return "", 0, contract.Error(ports.ErrBindingChanged, &id)
		}
		cfg, err := readSettings(l)
		return scope.Task.Repository.Key, cfg.noticePolicy().CompletionTTL, err
	}
}

func (l Layout) boardDeliveryMute(a ports.Authorizer) func(context.Context, ports.Caller, ports.TaskID, ports.BoardNoticeKind) (ports.ErrorCode, error) {
	return func(ctx context.Context, c ports.Caller, id ports.TaskID, kind ports.BoardNoticeKind) (ports.ErrorCode, error) {
		cfg, err := readSettings(l)
		if err != nil {
			return "", err
		}
		policy := cfg.noticePolicy()
		if !policy.Enabled {
			return "NOTIFICATIONS_DISABLED", nil
		}
		if len(cfg.MutedRepos) != 0 {
			scope, err := a.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: id}})
			if err != nil {
				return "", err
			}
			repo := scope.Repo
			if repo == nil && scope.Task != nil {
				repo = &scope.Task.Repository
			}
			if repo == nil || cfg.muted(repo.Root) {
				return "REPOSITORY_MUTED", nil
			}
		}
		if (policy.Mode == ports.NotificationQuiet || policy.ModeSource == ports.NotificationLegacyDefault) && kind == ports.BoardNoticeStalled {
			return ports.NotificationModeSuppressed, nil
		}
		return "", nil
	}
}

// BoardCodexPoll is wired only on the host designated to deliver to its local
// Codex queue. No network messaging adapter is constructed by this process.
func (l Layout) BoardCodexPoll(g *gateway.Gateway, config func() auth.Config, fault func(ports.ErrorCode)) func(context.Context) {
	s, ok := g.Backend.Notification.(application.BoardNotifications)
	if !ok {
		return func(context.Context) {}
	}
	s.Board = g.Backend.Board
	s.PolicyCurrent = auth.NotificationPolicyCurrent
	return func(ctx context.Context) {
		settings, err := readSettings(l)
		if err != nil || !settings.noticePolicy().Enabled {
			return
		}
		// Reuse the ordinary repository visibility checks and honor current
		// repository mute policy before sampling or starting an attempt.
		cfg := config()
		for _, p := range cfg.Principals {
			if len(p.NotificationTargets[ports.ChannelCodex]) == 0 {
				continue
			}
			w := s
			call := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
			reauth := func(ctx context.Context) context.Context {
				current := config()
				return auth.WithNotificationConfig(auth.WithPrincipal(auth.WithConfig(ctx, current), current.Principals[p.Name]), config)
			}
			if err := pollBoardCodex(ctx, w, call, reauth, codexNoticeSender{layout: l}); err != nil && fault != nil && ctx.Err() == nil {
				fault("BOARD_CODEX_DELIVERY_UNCONFIRMED")
			}
		}
	}
}

func pollBoardCodex(ctx context.Context, s application.BoardNotifications, caller ports.Caller,
	reauth func(context.Context) context.Context, sender observer.BoardCodexSender,
) error {
	read, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return observer.DeliverBoardCodex(read, s, caller, reauth, sender)
}

// RunBoardNotificationOutbox materializes authorized Feishu and workbench
// events on the API authority, even while the consumer is offline.
func RunBoardNotificationOutbox(ctx context.Context, g *gateway.Gateway, config func() auth.Config, fault func(ports.ErrorCode)) {
	s, ok := g.Backend.Notification.(application.BoardNotifications)
	if !ok || s.Store == nil {
		return
	}
	s.Board, s.PolicyCurrent = g.Backend.Board, auth.NotificationPolicyCurrent
	for ctx.Err() == nil {
		cfg := config()
		for _, p := range cfg.Principals {
			caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
			read := auth.WithNotificationConfig(auth.WithPrincipal(auth.WithConfig(ctx, cfg), p), config)
			if len(p.NotificationTargets[ports.ChannelFeishu]) != 0 {
				sampleBoardNotificationRoutes(read, s, caller, ports.ChannelFeishu, fault)
			}
			if p.Personal {
				sampleBoardNotificationRoutes(read, s, caller, ports.ChannelWorkbenchInbox, fault)
			}
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func sampleBoardNotificationRoutes(ctx context.Context, s application.BoardNotifications, caller ports.Caller,
	channel ports.NotificationChannel, fault func(ports.ErrorCode),
) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for cursor := ""; ctx.Err() == nil; {
		page, err := s.Routes(ctx, caller, channel, cursor)
		if err != nil {
			reportBoardSamplingFault(ctx, err, fault)
			return
		}
		for _, route := range page.Routes {
			if _, err := s.Pending(ctx, caller, route.ID); err != nil {
				reportBoardSamplingFault(ctx, err, fault)
			}
		}
		if page.Next == "" {
			return
		}
		cursor = page.Next
	}
}

func reportBoardSamplingFault(ctx context.Context, err error, fault func(ports.ErrorCode)) {
	if fault != nil && ctx.Err() == nil && !record.Is(err, ports.ErrStaleRequest) &&
		!record.Is(err, ports.ErrNotFound) && !record.Is(err, ports.ErrForbidden) {
		fault("BOARD_NOTIFICATION_OUTBOX_UNAVAILABLE")
	}
}
