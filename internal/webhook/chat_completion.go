package webhook

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type completionWatch struct {
	message
	key, scope, repo, taskID string
	admittedAt               int64
}

func (s *store) dueCompletion(ctx context.Context, now time.Time) (completionWatch, error) {
	var c completionWatch
	err := s.db.QueryRowContext(ctx, `SELECT j.key,j.provider,j.tenant,j.app,COALESCE(draft.message_id,j.message_id),
		j.chat_id,j.sender_id,j.direct,j.chat_scope,j.repo,j.task_id,j.admitted_at
		FROM jobs j LEFT JOIN jobs draft ON draft.kind='project_choice' AND draft.state='chosen' AND draft.explicit_id=j.key
		WHERE j.completion_state='pending' AND j.next_at<=? AND j.reply_state NOT IN ('pending','in_flight')
		AND NOT EXISTS (SELECT 1 FROM feishu_notice_receipts r WHERE r.task_id=j.task_id
			AND r.target=j.tenant||'/'||j.app||'/'||CASE WHEN j.direct=1 THEN j.sender_id ELSE j.chat_id END
			AND r.state IN ('uncertain','confirm_pending','sent') AND r.kind IN ('completed','stopped','failed'))
		ORDER BY j.next_at,j.key LIMIT 1`, now.UnixMilli()).
		Scan(&c.key, &c.provider, &c.tenant, &c.app, &c.id, &c.chat, &c.sender, &c.direct, &c.scope, &c.repo, &c.taskID, &c.admittedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return c, err
}

func (w chatWorker) stepCompletion(ctx context.Context) (bool, error) {
	if w.cfg.notificationOutbox {
		return false, nil
	}
	c, err := w.store.dueCompletion(ctx, w.now())
	if err != nil || c.key == "" {
		return false, err
	}
	route, allowed := w.cfg.admissionRoute(c.message, c.repo)
	if c.scope == "" || c.scope != w.cfg.chatScope(c.message) || !allowed {
		return true, w.store.finishCompletion(ctx, c, "", w.now())
	}
	call, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var resultKey string
	if route.project == "" {
		resultKey = chatResultKey(c.key)
	}
	status, ok := w.ato.taskStatusWithResult(call, c.taskID, c.repo, resultKey)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if ok {
		var text string
		switch status.State {
		case "completed", "passed":
			text = "ATO 任务 " + c.taskID + " 已完成。"
			failed := status.Reason == "CHECKS_FAILED"
			for _, check := range status.Checks {
				if check.State == "failed" || check.State == "error" {
					failed = true
				}
			}
			if failed {
				text = "ATO 运行已结束，验收检查未通过。任务 " + c.taskID
				break
			}
			var summary string
			if resultKey != "" {
				summary = w.cfg.redactChat(status.Summary)
			}
			if validMaterial(summary, 4096) {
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
			text = "ATO 任务 " + c.taskID + " 执行失败，未取得通过验收的结果。"
		case "stopped", "cancelled", "invalidated":
			text = "ATO 任务 " + c.taskID + " 已结束，未取得通过验收的结果。"
		}
		if text != "" {
			return true, w.store.finishCompletion(ctx, c, text, w.now())
		}
	}
	delay := 20 * time.Second
	if w.now().Sub(time.UnixMilli(c.admittedAt)) > time.Hour {
		delay = 5 * time.Minute
	}
	_, err = w.store.db.ExecContext(ctx, `UPDATE jobs SET next_at=? WHERE key=? AND completion_state='pending'`,
		w.now().Add(delay).UnixMilli(), c.key)
	return true, err
}

// Store the result and close the poll in the same transaction. Delivery uses
// the ordinary Feishu outbox and a distinct, stable UUID for this one reply.
func (s *store) finishCompletion(ctx context.Context, c completionWatch, reply string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state := "skipped"
	if reply != "" {
		key, err := completionReplyKey(c.key)
		if err != nil {
			return err
		}
		m := c.message
		m.kind, m.target = chatCompletion, c.key
		a := admission{key: key, fingerprint: key, message: m, repo: c.repo}
		if err := insertAdmission(ctx, tx, a, now); err != nil {
			return err
		}
		if err := expectOne(tx.ExecContext(ctx, `UPDATE jobs SET state='done',chat_scope=?,task_id=?,reply_state='pending',reply_text=?
			WHERE key=? AND kind=? AND state='pending'`, c.scope, c.taskID, reply, key, chatCompletion)); err != nil {
			return err
		}
		state = "queued"
	}
	if err := expectOne(tx.ExecContext(ctx, `UPDATE jobs SET completion_state=?,
		chat_answer=CASE WHEN ?<>'' THEN ? ELSE chat_answer END WHERE key=? AND completion_state='pending'`,
		state, reply, reply, c.key)); err != nil {
		return err
	}
	return tx.Commit()
}
