package observer

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type BoardCodexSender interface {
	ports.NoticeSender
	VerifyTarget(context.Context, string) (bool, error)
}

// DeliverBoardCodex drains one enrolled principal's Codex routes. Reauthenticate
// reloads the principal before every send intent, including destination grants.
func DeliverBoardCodex(ctx context.Context, s application.BoardNotifications, caller ports.Caller,
	reauthenticate func(context.Context) context.Context, sender BoardCodexSender,
) error {
	var firstErr error
	slots := make(queueSlots)
	for cursor := ""; ctx.Err() == nil; {
		page, err := s.Routes(reauthenticate(ctx), caller, ports.ChannelCodex, cursor)
		if err != nil {
			return err
		}
		for _, route := range page.Routes {
			notices, err := s.Pending(reauthenticate(ctx), caller, route.ID)
			if err != nil {
				if !record.Is(err, ports.ErrNotFound) && firstErr == nil {
					firstErr = err
				}
				continue
			}
			for _, notice := range notices {
				if slots[strings.ToLower(route.Target)] {
					break
				}
				if err := deliverBoardCodex(ctx, s, caller, reauthenticate, sender, route, notice, slots); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	return firstErr
}

func deliverBoardCodex(ctx context.Context, s application.BoardNotifications, c ports.Caller,
	reauthenticate func(context.Context) context.Context, sender BoardCodexSender, route ports.NotificationRoute, n ports.BoardNotice, slots queueSlots,
) error {
	read, stopRead := context.WithTimeout(ctx, 15*time.Second)
	defer stopRead()
	ok, err := sender.VerifyTarget(read, route.Target)
	if err != nil && !record.Is(err, ports.ErrUnsupportedCapability) {
		return err
	}
	if !ok {
		err := s.UnavailableCodexDestination(reauthenticate(read), c, route.ID, n.ID)
		if record.Is(err, ports.ErrNotFound) || record.Is(err, ports.ErrStaleRequest) {
			return nil
		}
		return err
	}
	release, ready, err := slots.acquire(read, sender, route.Target)
	if err != nil || !ready {
		return err
	}
	defer release()
	intent, err := s.Begin(reauthenticate(read), c, ports.ChannelCodex, route.ID, n.ID)
	if record.Is(err, ports.ErrNotFound) || record.Is(err, ports.ErrStaleRequest) || record.Is(err, ports.ErrRequestConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.VerifyAttempt(reauthenticate(read), c, ports.ChannelCodex, route.ID, intent.ID, intent.Attempt); err != nil {
		return err
	}
	body := fmt.Sprintf("ATO %s · %s\n%s", intent.TaskID, intent.Kind, intent.Path)
	if summary := notice.DeliverySummary(intent); summary != "" {
		body = fmt.Sprintf("ATO %s\n任务 %s · %s", summary, intent.TaskID, intent.Path)
	}
	if intent.Kind == ports.BoardNoticeStalled {
		body = fmt.Sprintf("ATO %s 的运行 %s 仍存活，长时间无可见进展。\n%s", intent.TaskID, *intent.RunID, intent.Path)
	}
	a := ports.NoticeAttempt{
		Notice: ports.Notification{TaskID: intent.TaskID, Target: &route.Target, State: ports.NoticeUnknown,
			Body: body},
		AttemptID: intent.Attempt, Binding: ports.SHA256(intent.ID),
	}
	slots.attempted(sender, route.Target)
	send, stopSend := context.WithTimeout(ctx, 25*time.Second)
	receipt, err := sender.Send(send, a)
	stopSend()
	if err != nil || !validReceipt(a, receipt) {
		return errUnavailable
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer stop()
	_, err = s.Confirm(reauthenticate(finish), c, ports.ChannelCodex, route.ID, intent.ID, intent.Attempt, strings.ToLower(receipt.MessageID))
	return err
}

func RunBoardCodex(ctx context.Context, poll func(context.Context)) {
	periodic(ctx, 2*time.Second, poll)
}
