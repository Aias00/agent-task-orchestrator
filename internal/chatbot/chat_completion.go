package chatbot

import (
	"context"
	"fmt"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func (w chatWorker) stepCompletion(ctx context.Context) (bool, error) {
	if w.host.NotificationOutbox() {
		return false, nil
	}
	c, err := w.host.DueCompletion(ctx, w.now())
	if err != nil || c.Key == "" {
		return false, err
	}
	if !c.Authorized {
		return true, w.host.RecordCompletion(ctx, c.Key, "", w.now())
	}
	call, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	status, ok := w.host.CompletionStatus(call, c.Key)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if ok {
		var text string
		switch status.State {
		case "completed", "passed":
			text = "ATO 任务 " + c.TaskID + " 已完成。"
			failed := status.Reason == "CHECKS_FAILED"
			for _, check := range status.Checks {
				if check.State == "failed" || check.State == "error" {
					failed = true
				}
			}
			if failed {
				text = "ATO 运行已结束，验收检查未通过。任务 " + c.TaskID
				break
			}
			var summary string
			if c.Project == "" {
				summary = w.runtime.Redact(status.Summary)
			}
			if webhook.ValidMaterial(summary, 4096) {
				text += "\n\n" + summary
			} else {
				text += "本次运行没有可分享的结果摘要。"
				passed := 0
				for _, check := range status.Checks {
					if check.State == "passed" {
						passed++
					}
				}
				if passed > 0 {
					text += fmt.Sprintf("ATO 记录了 %d 项通过的验收检查。", passed)
				}
			}
		case "failed":
			text = "ATO 任务 " + c.TaskID + " 执行失败，未取得通过验收的结果。"
		case "stopped", "cancelled", "invalidated":
			text = "ATO 任务 " + c.TaskID + " 已结束，未取得通过验收的结果。"
		}
		if text != "" {
			return true, w.host.RecordCompletion(ctx, c.Key, text, w.now())
		}
	}
	delay := 20 * time.Second
	if w.now().Sub(c.AdmittedAt) > time.Hour {
		delay = 5 * time.Minute
	}
	return true, w.host.DeferCompletion(ctx, c.Key, w.now().Add(delay))
}
