package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

type feishuNoticeWorker struct {
	store  *store
	cfg    settings
	ato    submitter
	client *feishuReplies
}

func (w feishuNoticeWorker) run(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := w.poll(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	return nil
}

const routeAPI = "/api/v1/notification-routes"

func (s submitter) noticeRequest(ctx context.Context, method, path string, args map[string]any, out any) bool {
	res, ok := s.noticeOperation(ctx, method, path, args)
	return ok && res.OK && len(res.Data) > 0 && json.Unmarshal(res.Data, out) == nil
}

func (s submitter) noticeOperation(ctx context.Context, method, path string, args map[string]any) (ATOResult, bool) {
	op := ports.OpBoardNotificationRead
	if method == http.MethodPost {
		op = ports.OpBoardNotificationSend
	}
	rt := catalog.Route{Method: method, Path: path, Operation: op}
	return s.callOperation(ctx, rt, args, "")
}

func (cfg settings) noticeRecipient(target string) (kind, id string, ok bool) {
	parts := strings.Split(target, "/")
	if len(parts) != 3 || parts[0] != cfg.feishu.tenant || parts[1] != cfg.feishu.app {
		return "", "", false
	}
	id = parts[2]
	switch {
	case feishuID(id, "oc_") && len(cfg.routes[id].senders) > 0:
		return "chat_id", id, true
	case feishuSender(id) && id != cfg.feishu.bot:
		_, direct := cfg.directRoutes[id]
		return "open_id", id, direct || len(cfg.groups[id]) > 0
	default:
		return "", "", false
	}
}

func (w feishuNoticeWorker) poll(ctx context.Context) error {
	if err := w.confirmPending(ctx); err != nil {
		return err
	}
	for cursor := ""; ctx.Err() == nil; {
		var page struct {
			Routes []ports.NotificationRoute `json:"routes"`
			Next   string                    `json:"next_cursor,omitempty"`
		}
		args := map[string]any{"channel": "feishu"}
		if cursor != "" {
			args["cursor"] = cursor
		}
		if !w.ato.noticeRequest(ctx, http.MethodGet, routeAPI, args, &page) {
			return nil
		}
		for _, route := range page.Routes {
			kind, id, allowed := w.cfg.noticeRecipient(route.Target)
			if !allowed || route.Revoked || route.Channel != ports.ChannelFeishu || !contract.ValidSHA(ports.SHA256(route.ID)) {
				continue
			}
			var notices []ports.BoardNotice
			if !w.ato.noticeRequest(ctx, http.MethodGet, routeAPI+"/{route_id}/outbox", map[string]any{"route_id": route.ID}, &notices) {
				continue
			}
			for _, notice := range notices {
				if err := w.deliver(ctx, route, notice, kind, id); err != nil {
					return err
				}
			}
		}
		if page.Next == "" || !contract.ValidSHA(ports.SHA256(page.Next)) || page.Next <= cursor {
			return nil
		}
		cursor = page.Next
	}
	return ctx.Err()
}

const deliveryAPI = routeAPI + "/{route_id}/outbox/{delivery_id}"

func (s *store) terminalNoticeIssued(ctx context.Context, task, target string) (bool, error) {
	var issued bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feishu_notice_receipts WHERE task_id=? AND target=?
		AND state IN ('uncertain','confirm_pending','sent') AND kind IN ('completed','stopped','failed'))`, task, target).Scan(&issued)
	return issued, err
}

func (w feishuNoticeWorker) deliver(ctx context.Context, route ports.NotificationRoute, n ports.BoardNotice, kind, id string) error {
	if n.RouteID != route.ID || n.State != ports.BoardNoticePending || !contract.ValidSHA(ports.SHA256(n.ID)) ||
		n.TaskID != route.Task || !slices.Contains(route.Events, n.Kind) {
		return nil
	}
	if noticeText(route, n, w.cfg.taskWebURL) == "" {
		return nil
	}
	var existing bool
	if err := w.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feishu_notice_receipts WHERE route_id=? AND delivery_id=?)`, route.ID, n.ID).Scan(&existing); err != nil {
		return err
	}
	if existing {
		return nil
	}
	deliveryUpdate := n.OutcomeChanged && n.Outcome != nil && n.Outcome.Update > 0
	if !deliveryUpdate && (n.Kind == ports.BoardNoticeCompleted || n.Kind == ports.BoardNoticeStopped || n.Kind == ports.BoardNoticeFailed) {
		issued, err := w.store.terminalNoticeIssued(ctx, string(n.TaskID), route.Target)
		if err != nil || issued {
			return err
		}
		// Polling-mode sends can retain a receipt across the switch to the outbox.
		var sentOrReserved bool
		err = w.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs
			WHERE kind='chat_completion' AND provider='feishu' AND task_id=? AND tenant=? AND app=?
			AND CASE WHEN direct=1 THEN sender_id ELSE chat_id END=?
			AND reply_state IN ('sent','in_flight','uncertain'))`, n.TaskID, w.cfg.feishu.tenant, w.cfg.feishu.app, id).Scan(&sentOrReserved)
		if err != nil || sentOrReserved {
			return err
		}
	}
	var suffix string
	if !deliveryUpdate && kind == "open_id" && n.Kind == ports.BoardNoticeCompleted && contract.ValidProduct(n.ProductID) {
		summary, err := w.privateResult(ctx, n, id)
		if err != nil {
			return err
		}
		if summary != "" {
			suffix = "\n\n" + summary
		}
	}
	token := w.client.tenantToken(ctx)
	if token == "" {
		return nil
	}
	args := map[string]any{"route_id": route.ID, "delivery_id": n.ID}
	var intent ports.BoardNotice
	if !w.ato.noticeRequest(ctx, http.MethodPost, deliveryAPI+"/begin", args, &intent) ||
		!matchingFeishuListing(n, intent) || intent.State != ports.BoardNoticeUncertain || !contract.ValidID(intent.Attempt, "claim") {
		return nil
	}
	record := feishuNoticeReceipt{route: route.ID, id: n.ID, attempt: intent.Attempt}
	// Core Begin already crossed the durable send-intent boundary. Local state
	// preserves a provider receipt if core confirmation needs to be retried.
	inserted, err := w.store.db.ExecContext(ctx, `INSERT INTO feishu_notice_receipts
		(route_id,delivery_id,attempt_id,task_id,target,kind,state) VALUES(?,?,?,?,?,?,'uncertain')
		ON CONFLICT(route_id,delivery_id) DO NOTHING`,
		record.route, record.id, record.attempt, string(n.TaskID), route.Target, n.Kind)
	if err != nil {
		return err
	}
	if count, err := inserted.RowsAffected(); err != nil || count == 0 {
		return err
	}
	args["attempt_id"] = intent.Attempt
	var current ports.BoardNotice
	if !w.ato.noticeRequest(ctx, http.MethodGet, deliveryAPI, args, &current) ||
		!matchingFeishuNotice(intent, current) || intent.Attempt != current.Attempt || current.State != ports.BoardNoticeUncertain {
		return expectOne(w.store.db.ExecContext(ctx, `UPDATE feishu_notice_receipts SET state='withheld' WHERE route_id=? AND delivery_id=?`,
			record.route, record.id))
	}
	// Only the verified send intent owns the outgoing copy. A legacy
	// listing can omit the summary, and a legacy authority can omit it at Begin.
	text := noticeText(route, current, w.cfg.taskWebURL) + suffix
	record.message = w.client.sendNotice(ctx, token, kind, id, n.ID, w.cfg.redactHost(text))
	if record.message == "" {
		return nil
	}
	// Finishing an already issued send must survive graceful cancellation.
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := expectOne(w.store.db.ExecContext(save, `UPDATE feishu_notice_receipts SET message_id=?, state='confirm_pending'
		WHERE route_id=? AND delivery_id=? AND attempt_id=? AND state='uncertain'`, record.message, record.route, record.id, record.attempt)); err != nil {
		return err
	}
	return w.confirm(ctx, record)
}

func (w feishuNoticeWorker) privateResult(ctx context.Context, n ports.BoardNotice, recipient string) (string, error) {
	var m message
	var key, repo, node, scope string
	err := w.store.db.QueryRowContext(ctx, `SELECT key,repo,route_node,chat_scope,provider,tenant,app,chat_id,sender_id,direct FROM jobs
		WHERE kind='' AND state='submitted' AND project_id='' AND chat_scope<>'' AND provider='feishu'
		AND task_id=? AND tenant=? AND app=? AND direct=1 AND sender_id=? ORDER BY rowid LIMIT 1`,
		n.TaskID, w.cfg.feishu.tenant, w.cfg.feishu.app, recipient).
		Scan(&key, &repo, &node, &scope, &m.provider, &m.tenant, &m.app, &m.chat, &m.sender, &m.direct)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, allowed := w.cfg.followupRoutes(m)[repo]; !allowed || !w.cfg.chatPlacementAllowed(m, scope, repo, "", node) {
		return "", nil
	}
	status, ok := w.ato.taskStatusWithResult(ctx, string(n.TaskID), repo, chatResultKey(key))
	summary := w.cfg.redactChat(status.Summary)
	if !ok || status.State != "completed" || status.Product.ID != n.ProductID || !ValidMaterial(summary, 4096) {
		return "", ctx.Err()
	}
	return summary, nil
}

func matchingFeishuListing(listed, intent ports.BoardNotice) bool {
	if listed.Summary == "" || intent.Summary == "" {
		listed.Summary = intent.Summary
	}
	return matchingFeishuNotice(listed, intent)
}

func matchingFeishuNotice(a, b ports.BoardNotice) bool {
	return !a.InvalidSummary && !b.InvalidSummary && a.ID == b.ID && a.RouteID == b.RouteID && a.TaskID == b.TaskID && a.Kind == b.Kind &&
		a.Path == b.Path && a.ProductID == b.ProductID && a.Summary == b.Summary && a.Reason == b.Reason && a.Responsible == b.Responsible &&
		a.OutcomeChanged == b.OutcomeChanged && samePointer(a.Outcome, b.Outcome) &&
		a.OccurrenceID == b.OccurrenceID && samePointer(a.RunID, b.RunID) && samePointer(a.Generation, b.Generation)
}

func samePointer[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func noticeText(route ports.NotificationRoute, n ports.BoardNotice, origin string) string {
	title, path := "", "/workbench/board"
	switch n.Kind {
	case ports.BoardNoticeQuestion:
		if !contract.ValidToken(n.OccurrenceID) {
			return ""
		}
		if n.Reason == "REVIEW_CHANGES_REQUESTED" {
			title = "ATO 待拍板 · 审查已达轮次上限"
		} else {
			title = "ATO 待处理 · 有问题需要答复"
		}
	case ports.BoardNoticeAcceptance:
		if n.OccurrenceID != "" && !task.ValidOccurrence(n.OccurrenceID) {
			return ""
		}
		title, path = "ATO 待处理 · 等待人工验收", "/workbench"
		if n.Outcome != nil && n.Outcome.Manual == ports.NoticeStepUnverified {
			title = "ATO 人工验收回执待核实"
		}
	case ports.BoardNoticeBlocked:
		title = "ATO 待处理 · 任务受阻"
	case ports.BoardNoticeStalled:
		title = "ATO 运行仍存活 · 长时间无可见进展"
	case ports.BoardNoticeCompleted:
		title = "ATO 完成 · 已通过验收"
		if n.Outcome != nil {
			switch {
			case n.OutcomeChanged:
				title = "ATO 交付回执更新"
			case n.Outcome.Stage == ports.NoticeMemberPassed:
				title = "ATO 阶段结果"
			case n.Outcome.Stage == ports.NoticeRunFinished:
				title = "ATO 运行结果"
			}
		}
	case ports.BoardNoticeStopped:
		title = "ATO 结束 · 已停止"
	case ports.BoardNoticeFailed:
		title = "ATO 结束 · 执行失败"
	default:
		return ""
	}
	if origin == "" || !contract.ValidID(string(route.Root), "task") || !contract.ValidID(string(n.TaskID), "task") {
		return ""
	}
	values := url.Values{"task_id": {string(n.TaskID)}}
	if n.Kind == ports.BoardNoticeAcceptance || route.Root != n.TaskID {
		values.Set("root_task_id", string(route.Root))
	}
	if n.Kind != ports.BoardNoticeStalled && n.OccurrenceID != "" && contract.ValidToken(n.OccurrenceID) {
		values.Set("occurrence_id", n.OccurrenceID)
	} else if n.Kind == ports.BoardNoticeAcceptance {
		// Board notices can precede the creation of an acceptance occurrence.
		// Keep the advertised product bound even if the recipient opens it later.
		if contract.ValidProduct(n.ProductID) {
			values.Set("product_id", string(n.ProductID))
		}
		if n.RunID != nil && contract.ValidID(string(*n.RunID), "run") {
			values.Set("run_id", string(*n.RunID))
		}
		if route.Root != n.TaskID && n.Generation != nil && *n.Generation >= 0 {
			values.Set("generation", strconv.FormatInt(int64(*n.Generation), 10))
		}
	}
	if summary := notice.DeliverySummary(n); summary != "" {
		title += "\n" + summary
	}
	text := fmt.Sprintf("%s\n任务 %s", title, n.TaskID)
	if contract.ValidToken(string(n.Reason)) {
		text += "\n原因 " + string(n.Reason)
	}
	if n.Responsible != ports.ResponsibleNone && contract.ValidToken(string(n.Responsible)) {
		text += " · 处理方 " + string(n.Responsible)
	}
	if contract.ValidProduct(n.ProductID) {
		text += "\n产物 " + string(n.ProductID)
	}
	return text + "\n" + origin + path + "?" + values.Encode()
}

type feishuNoticeReceipt struct {
	route, id, attempt, message string
}

func (w feishuNoticeWorker) confirmPending(ctx context.Context) error {
	rows, err := w.store.db.QueryContext(ctx, `SELECT route_id,delivery_id,attempt_id,message_id
		FROM feishu_notice_receipts WHERE state='confirm_pending' ORDER BY rowid`)
	if err != nil {
		return err
	}
	receipts, err := readFeishuReceipts(rows)
	if err != nil {
		return err
	}
	for _, r := range receipts {
		if err := w.confirm(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func readFeishuReceipts(rows *sql.Rows) ([]feishuNoticeReceipt, error) {
	defer rows.Close()
	var out []feishuNoticeReceipt
	for rows.Next() {
		var r feishuNoticeReceipt
		if err := rows.Scan(&r.route, &r.id, &r.attempt, &r.message); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (w feishuNoticeWorker) confirm(ctx context.Context, r feishuNoticeReceipt) error {
	if ctx.Err() != nil {
		return nil
	}
	args := map[string]any{"route_id": r.route, "delivery_id": r.id, "attempt_id": r.attempt, "receipt_id": r.message}
	res, ok := w.ato.noticeOperation(ctx, http.MethodPost, deliveryAPI+"/confirm", args)
	if !ok {
		return nil
	}
	if !res.OK {
		if res.Error != nil && (res.Error.Code == ports.ErrNotFound || res.Error.Code == ports.ErrForbidden) {
			return expectOne(w.store.db.ExecContext(ctx, `UPDATE feishu_notice_receipts SET state='withheld'
				WHERE route_id=? AND delivery_id=? AND state='confirm_pending'`, r.route, r.id))
		}
		return nil
	}
	var result ports.BoardNotice
	if len(res.Data) == 0 || json.Unmarshal(res.Data, &result) != nil ||
		result.ID != r.id || result.RouteID != r.route || result.Receipt != r.message ||
		result.Attempt != r.attempt || result.State != ports.BoardNoticeSent {
		return nil
	}
	return expectOne(w.store.db.ExecContext(ctx, `UPDATE feishu_notice_receipts SET state='sent'
		WHERE route_id=? AND delivery_id=? AND state='confirm_pending'`, r.route, r.id))
}
