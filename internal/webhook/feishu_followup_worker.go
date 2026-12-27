package webhook

import (
	"context"
	"fmt"
	"net/url"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (w *controlWorker) followup(ctx context.Context, c *control) (controlResult, error) {
	op := "query"
	if c.kind == inputCommand {
		op = "append"
	}
	a, allowed, err := w.cfg.resolveAssociation(ctx, w.store, c.message, c.association, op)
	if err != nil {
		return controlResult{}, err
	}
	if !allowed {
		return associationDenied(c.state), nil
	}
	allowed, err = w.authorizeAssociation(ctx, c.message, a, op)
	if err != nil {
		return controlResult{}, err
	}
	if !allowed {
		return associationDenied(c.state), nil
	}
	c.taskID = a.Task
	if op == "query" {
		return controlResult{state: "done", code: "followup_status"}, nil
	}
	status, ok := w.ato.taskStatus(ctx, a.Task, a.Repo)
	if ctx.Err() != nil {
		return controlResult{}, ctx.Err()
	}
	if !ok {
		return associationDenied(c.state), nil
	}
	// Reuse the frozen mutation key after interruption, even if the task settled.
	if c.state != inFlight && !status.AcceptsInput() {
		return controlResult{state: rejected, code: "followup_input_closed", text: "任务当前不接收补充材料。"}, nil
	}
	if err := w.store.reserveInput(ctx, *c, w.now()); err != nil {
		return controlResult{}, err
	}
	c.state = inFlight
	allowed, err = w.authorizeAssociation(ctx, c.message, a, op)
	if err != nil {
		return controlResult{}, err
	}
	if !allowed {
		return associationDenied(c.state), nil
	}
	result := w.appendFollowupInput(ctx, c, a)
	return result, ctx.Err()
}

func associationDenied(state string) controlResult {
	if state == inFlight {
		return controlResult{state: uncertain, code: "followup_denied", text: FollowupDenied}
	}
	return controlResult{state: rejected, code: "followup_denied", text: FollowupDenied}
}

func (w *controlWorker) followupReply(ctx context.Context, r replyIntent) (string, error) {
	if r.outcome == "followup_denied" {
		return FollowupDenied, nil
	}
	op := "append"
	if r.kind == followupCommand {
		op = "query"
	}
	m := r.message
	m.target = r.taskID
	a, allowed, err := w.cfg.resolveAssociation(ctx, w.store, m, r.association, op)
	if !allowed || err != nil {
		return FollowupDenied, err
	}
	text := r.text
	switch r.outcome {
	case "followup_status":
		status, ok := w.ato.taskStatus(ctx, a.Task, a.Repo)
		if !ok {
			return FollowupDenied, ctx.Err()
		}
		text = fmt.Sprintf("任务 %s 当前状态为 %s。", a.Task, status.State)
		if w.cfg.taskWebURL != "" {
			args := url.Values{"task_id": {a.Task}}
			if contract.ValidID(status.Parent, "task") {
				args.Set("root_task_id", status.Parent)
			}
			text += "\n" + w.cfg.taskWebURL + "/workbench/board?" + args.Encode()
		}
		delivery, err := w.associatedInputDelivery(ctx, r, a)
		if err != nil {
			return "", err
		}
		if delivery.Revision > 0 {
			fallback := fmt.Sprintf("最近一次补充已保存（修订 %d）。执行端是否采用尚未确认。", delivery.Revision)
			text += "\n" + inputDeliveryText(a.Task, delivery, fallback)
		}
	case "followup_input_stored":
		delivery, err := w.associatedInputDelivery(ctx, r, a)
		if err != nil {
			return "", err
		}
		text = inputDeliveryText(a.Task, delivery, text)
	}
	// Formatting uses the receiver's read grant. Before disclosing the reply,
	// verify both the operator's current ATO authority and the local association.
	allowed, err = w.authorizeAssociation(ctx, m, a, op)
	if !allowed || err != nil {
		return FollowupDenied, err
	}
	return text, nil
}

func (w *controlWorker) appendFollowupInput(ctx context.Context, c *control, a association) controlResult {
	revision, rejection := w.appendAssociatedInput(ctx, c, a)
	if revision > 0 {
		text := fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。执行端是否采用尚未确认。", a.Task, revision)
		return controlResult{state: "done", code: "followup_input_stored", text: text}
	}
	switch rejection {
	case ports.ErrNotFound, ports.ErrForbidden, ports.ErrAuthRequired, ports.ErrBindingChanged, ports.ErrInvalidRepo:
		return controlResult{state: rejected, code: "followup_denied", text: FollowupDenied}
	case ports.ErrInputTaskCompleted, ports.ErrStopped:
		return controlResult{state: rejected, code: "followup_input_closed", text: "任务已结束或停止，未保存补充材料。"}
	case ports.ErrInputLimit, ports.ErrUsage, ports.ErrBodyTooLarge, ports.ErrInvalidEvidence:
		return controlResult{state: rejected, code: "followup_input_rejected", text: "ATO 拒绝了这次补充材料。"}
	}
	return controlResult{state: uncertain, code: "followup_input_unconfirmed", text: inputUncertain}
}

func inputDeliveryText(task string, delivery inputDelivery, fallback string) string {
	if delivery.Withdrawn || delivery.Superseded {
		return fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。该材料已被撤回或替代。", task, delivery.Revision)
	}
	if delivery.CoveredBy != "" {
		return fmt.Sprintf("任务 %s 已保存补充材料，修订 %d。运行 %s 已采用。", task, delivery.Revision, delivery.CoveredBy)
	}
	return fallback
}
