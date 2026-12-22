package chatbot

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func (r *runtime) Followup(ctx context.Context, host webhook.ChatHost, c webhook.ChatControl, now time.Time) (webhook.ChatControl, webhook.ChatControlResult, error) {
	finish := func(result webhook.ChatControlResult) (webhook.ChatControl, webhook.ChatControlResult, error) {
		return c, result, nil
	}
	op := "query"
	if c.Kind == inputCommand {
		op = "append"
	}
	a, allowed, err := host.Association(ctx)
	if err != nil {
		return c, webhook.ChatControlResult{}, err
	}
	if !allowed || a.Task != c.Target {
		return finish(associationDenied(c.State))
	}
	c.TaskID = a.Task
	if op == "query" {
		return finish(webhook.ChatControlResult{State: "done", Code: "followup_status", Text: ""})
	}
	acceptsInput, ok := host.AssociatedInputPreflight(ctx)
	if ctx.Err() != nil {
		return c, webhook.ChatControlResult{}, ctx.Err()
	}
	if !ok {
		return finish(associationDenied(c.State))
	}
	// Replay an interrupted append with its original mutation key even if the
	// task subsequently settled. ATO returns its original durable receipt.
	if c.State != inFlight && !acceptsInput {
		return finish(webhook.ChatControlResult{State: rejected, Code: "followup_input_closed", Text: "任务当前不接收补充材料。"})
	}
	if err := host.ReserveInput(ctx, now); err != nil {
		return c, webhook.ChatControlResult{}, err
	}
	c.State = inFlight
	_, allowed, err = host.Association(ctx)
	if err != nil {
		return c, webhook.ChatControlResult{}, err
	}
	if !allowed {
		return finish(associationDenied(c.State))
	}
	result := appendInputReceipt(ctx, host, c.TaskID)
	if ctx.Err() != nil {
		return c, webhook.ChatControlResult{}, ctx.Err()
	}
	result.Code = "followup_" + result.Code
	return finish(result)
}

func associationDenied(state string) webhook.ChatControlResult {
	if state == inFlight {
		return webhook.ChatControlResult{State: uncertain, Code: "followup_denied", Text: webhook.FollowupDenied}
	}
	return webhook.ChatControlResult{State: rejected, Code: "followup_denied", Text: webhook.FollowupDenied}
}

func (rt *runtime) FollowupReply(ctx context.Context, host webhook.ChatHost, r webhook.ChatReply) (string, error) {
	if r.Outcome == "followup_denied" {
		return webhook.FollowupDenied, nil
	}
	a, allowed, err := host.Association(ctx)
	if !allowed || err != nil || a.Task != r.TaskID {
		return webhook.FollowupDenied, err
	}
	text := r.Text
	switch r.Outcome {
	case "followup_status":
		status, ok := host.AssociatedStatus(ctx)
		if !ok {
			return webhook.FollowupDenied, ctx.Err()
		}
		text = fmt.Sprintf("任务 %s 当前状态为 %s。", a.Task, status.State)
		if host.TaskWebURL() != "" {
			args := url.Values{"task_id": {a.Task}}
			if contract.ValidID(status.Parent, "task") {
				args.Set("root_task_id", status.Parent)
			}
			text += "\n" + host.TaskWebURL() + "/workbench/board?" + args.Encode()
		}
		delivery, err := host.AssociatedInputDelivery(ctx)
		if err != nil {
			return "", err
		}
		if delivery.Revision > 0 {
			fallback := fmt.Sprintf("最近一次补充已保存（修订 %d）。执行端是否采用尚未确认。", delivery.Revision)
			text += "\n" + inputDeliveryText(a.Task, delivery, fallback)
		}
	case "followup_input_stored":
		delivery, err := host.AssociatedInputDelivery(ctx)
		if err != nil {
			return "", err
		}
		text = inputDeliveryText(a.Task, delivery, text)
	}
	return text, nil
}

func appendInputReceipt(ctx context.Context, host webhook.ChatHost, task string) webhook.ChatControlResult {
	revision, rejection := host.AppendAssociatedInput(ctx)
	if revision > 0 {
		text := fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。执行端是否采用尚未确认。", task, revision)
		return webhook.ChatControlResult{State: "done", Code: "input_stored", Text: text}
	}
	switch rejection {
	case ports.ErrNotFound, ports.ErrForbidden, ports.ErrAuthRequired, ports.ErrBindingChanged, ports.ErrInvalidRepo:
		return webhook.ChatControlResult{State: rejected, Code: "denied", Text: webhook.FollowupDenied}
	case ports.ErrInputTaskCompleted, ports.ErrStopped:
		return webhook.ChatControlResult{State: rejected, Code: "input_closed", Text: "任务已结束或停止，未保存补充材料。"}
	case ports.ErrInputLimit, ports.ErrUsage, ports.ErrBodyTooLarge, ports.ErrInvalidEvidence:
		return webhook.ChatControlResult{State: rejected, Code: "input_rejected", Text: "ATO 拒绝了这次补充材料。"}
	}
	return webhook.ChatControlResult{State: uncertain, Code: "input_unconfirmed", Text: inputUncertain}
}

func inputDeliveryText(task string, delivery webhook.ChatInputDelivery, fallback string) string {
	if delivery.Withdrawn || delivery.Superseded {
		return fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。该材料已被撤回或替代。", task, delivery.Revision)
	}
	if delivery.CoveredBy != "" {
		return fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。运行 %s 已采用。", task, delivery.Revision, delivery.CoveredBy)
	}
	return fallback
}
