package host

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

// BoardCodexPoll is wired only on the host designated to deliver to its local
// Codex queue. No network messaging adapter is constructed by this process.
func (l Layout) BoardCodexPoll(g *gateway.Gateway, config func() auth.Config, fault func(ports.ErrorCode)) func(context.Context) {
	s := g.Backend.Notifications
	s.Board = g.Backend.ExecutionBoard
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
			w.AuthorizeTarget = func(ctx context.Context, caller ports.Caller, route ports.NotificationRoute) bool {
				if !auth.AuthorizeNotificationTarget(ctx, caller, route) || g.Backend.Authorizer == nil {
					return false
				}
				scope, err := g.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{
					Caller: caller, Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: route.Task},
				})
				current, settingsErr := readSettings(l)
				return err == nil && scope.Task != nil && settingsErr == nil &&
					current.noticePolicy().Enabled && !current.muted(scope.Task.Repository.Root)
			}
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
	s := g.Backend.Notifications
	if s.Store == nil {
		return
	}
	s.Board, s.PolicyCurrent = g.Backend.ExecutionBoard, auth.NotificationPolicyCurrent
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
