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

type queuedBoardDelivery struct {
	route ports.NotificationRoute
	event ports.BoardNotice
}

type completionGroup struct {
	session string
	repo    ports.RepoKey
}

// DeliverBoardCodex drains one enrolled principal's Codex routes. Reauthenticate
// reloads the principal before every send intent, including destination grants.
func DeliverBoardCodex(ctx context.Context, s application.BoardNotifications, caller ports.Caller,
	reauthenticate func(context.Context) context.Context, sender BoardCodexSender,
) error {
	var firstErr error
	slots := make(queueSlots)
	var groups []completionGroup
	expired := make(map[completionGroup][]queuedBoardDelivery)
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
				if notice.DeliveryIssue == ports.CompletionExpired {
					repo, _, err := s.OriginCompletionPolicy(reauthenticate(ctx), caller, route.Task)
					if err != nil {
						if firstErr == nil {
							firstErr = err
						}
						continue
					}
					key := completionGroup{strings.ToLower(route.Target), repo}
					if len(expired[key]) == 0 {
						groups = append(groups, key)
					}
					expired[key] = append(expired[key], queuedBoardDelivery{route, notice})
					continue
				}
				if slots[strings.ToLower(route.Target)] {
					continue
				}
				if err := deliverBoardCodex(ctx, s, caller, reauthenticate, sender, []queuedBoardDelivery{{route, notice}}, slots); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	// One pending summary per enrolled queue and repository. Each member
	// retains its own durable attempt and must pass current read permission.
	for _, key := range groups {
		if slots[key.session] {
			continue
		}
		if err := deliverBoardCodex(ctx, s, caller, reauthenticate, sender, expired[key], slots); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func deliverBoardCodex(ctx context.Context, s application.BoardNotifications, c ports.Caller,
	reauthenticate func(context.Context) context.Context, sender BoardCodexSender, entries []queuedBoardDelivery, slots queueSlots,
) error {
	route, n := entries[0].route, entries[0].event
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
	release, reachability, err := slots.acquire(read, sender, route.Target)
	if err != nil || reachability == ports.ControllerQueueOccupied {
		return err
	}
	defer release()
	var batch []ports.BoardNotice
	var earliest, latest time.Time
	for _, entry := range entries {
		intent, err := s.Begin(reauthenticate(read), c, ports.ChannelCodex, entry.route.ID, entry.event.ID)
		if record.Is(err, ports.ErrNotFound) || record.Is(err, ports.ErrStaleRequest) || record.Is(err, ports.ErrRequestConflict) {
			continue
		}
		if err != nil {
			return err
		}
		if (intent.DeliveryIssue == ports.CompletionExpired) != (n.DeliveryIssue == ports.CompletionExpired) {
			return errUnavailable
		}
		if at := entry.event.UpdatedAt; at != nil {
			if earliest.IsZero() || at.Before(earliest) {
				earliest = at.UTC()
			}
			if at.After(latest) {
				latest = at.UTC()
			}
		}
		batch = append(batch, intent)
	}
	if len(batch) == 0 {
		return nil
	}
	for _, intent := range batch {
		if _, err := s.VerifyAttempt(reauthenticate(read), c, ports.ChannelCodex, intent.RouteID, intent.ID, intent.Attempt); err != nil {
			return err
		}
	}
	intent := batch[0]
	body := fmt.Sprintf("ATO %s · %s\n%s", intent.TaskID, intent.Kind, intent.Path)
	if summary := notice.DeliverySummary(intent); summary != "" {
		body = fmt.Sprintf("ATO %s\n任务 %s · %s", summary, intent.TaskID, intent.Path)
	}
	if intent.DeliveryIssue == ports.CompletionExpired {
		body = fmt.Sprintf("ATO 跳过了本仓库 %d 条过期的完成通知（%s 至 %s，UTC）。用 ato list --repo PATH 查找原任务。结果查询示例：ato status %s。",
			len(batch), earliest.Format(time.RFC3339), latest.Format(time.RFC3339), intent.TaskID)
	} else if intent.Kind == ports.BoardNoticeStalled {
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
	for _, issued := range batch {
		if _, e := s.Confirm(reauthenticate(finish), c, ports.ChannelCodex, issued.RouteID, issued.ID, issued.Attempt, strings.ToLower(receipt.MessageID)); e != nil && err == nil {
			err = e
		}
	}
	return err
}

func RunBoardCodex(ctx context.Context, poll func(context.Context)) {
	periodic(ctx, 2*time.Second, poll)
}
