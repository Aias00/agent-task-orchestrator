package webhook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Preserve ordinary replies to legacy jobs, but never treat a response to a
// conversational answer or its ATO action as implicit task input.
func (h chatHost) AdmitTurn(ctx context.Context, policy ChatTurnAdmission) (legacy bool, err error) {
	if h.inbound == nil {
		return false, errChatScope
	}
	m, routes, now := h.inbound.message.forChat(), h.inbound.routes, h.inbound.now
	key, err := m.core().key()
	if err != nil {
		return false, err
	}
	tx, err := h.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if m.Parent != "" && policy.LegacyParent {
		if legacy, err := legacyChatParent(ctx, tx, m, routes); err != nil || legacy {
			return legacy, err
		}
	}

	previous, err := chatPredecessor(ctx, tx, m, policy.Scope, policy.FollowSince)
	if err != nil {
		return false, err
	}
	if !m.ChatFallback && previous == "" {
		return false, nil
	}

	a, err := (route{}).freeze(m.core())
	if err != nil {
		return false, err
	}
	a.chatScope = policy.Scope
	if err := insertAdmission(ctx, tx, a, now); err != nil {
		return false, err
	}
	if len(policy.Summary) > 0 && m.Threaded && m.Kind == ChatTurn {
		items, err := json.Marshal(policy.Summary)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO feishu_summaries(key,items)
			SELECT key,? FROM jobs WHERE key=? AND fingerprint=?`, string(items), key, a.fingerprint); err != nil {
			return false, err
		}
	}
	// A conflict or redelivery never changes the first scope, input or link.
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET chat_scope=?,chat_previous=?,chat_prompt=?,request=X''
		WHERE key=? AND kind='chat' AND chat_prompt=''`, policy.Scope, previous, m.Material, key)
	if err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func legacyChatParent(ctx context.Context, tx *sql.Tx, m ChatMessage, routes projectGroup) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT repo FROM jobs
		WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?)
		AND chat_prompt='' AND kind<>'chat_completion' AND (`+referenceableJob+` OR kind='project_choice')
		AND (message_id=? OR (reply_state='sent' AND reply_id=?))`,
		m.Provider, m.Tenant, m.App, m.Chat, m.Direct, m.Direct, m.Sender, m.Parent, m.Parent)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return false, err
		}
		if _, ok := routes[repo]; ok || repo == "" {
			return true, nil
		}
	}
	return false, rows.Err()
}

func chatPredecessor(ctx context.Context, tx *sql.Tx, m ChatMessage, scope string, since time.Time) (string, error) {
	var key string
	cutoff := since.UnixMilli()
	if m.Parent == "" && m.Root == "" {
		if m.Threaded && !m.Direct {
			return "", nil
		}
		err := tx.QueryRowContext(ctx, `SELECT key FROM jobs WHERE chat_scope=? AND chat_prompt<>''
			AND message_id<>? AND parent_id='' AND root_id='' AND admitted_at>=? ORDER BY rowid DESC LIMIT 1`,
			scope, m.ID, cutoff).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return key, err
	}
	// A delivered list belongs to its group. Any routed member may select
	// from the exact quoted message, without sharing private chat history.
	if !m.Direct && m.Parent != "" {
		err := tx.QueryRowContext(ctx, `SELECT key FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND direct=0 AND kind='chat' AND outcome='cleanup_list' AND reply_state='sent' AND reply_id=? AND admitted_at>=?`, m.Provider, m.Tenant, m.App, m.Chat, m.Parent, cutoff).Scan(&key)
		if !errors.Is(err, sql.ErrNoRows) {
			return key, err
		}
	}
	if m.Threaded {
		cutoff = 0
	}
	for _, ref := range []string{m.Parent, m.Root} {
		if ref == "" {
			continue
		}
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN kind='chat_completion' THEN explicit_id ELSE key END
			FROM jobs WHERE chat_scope=? AND admitted_at>=? AND message_id<>? AND
			(chat_prompt<>'' OR kind='chat_completion') AND
			(message_id=? OR (reply_id=? AND reply_state='sent'))
			ORDER BY rowid DESC LIMIT 1`, scope, cutoff, m.ID, ref, ref).Scan(&key)
		if !errors.Is(err, sql.ErrNoRows) {
			return key, err
		}
	}
	// A callback may arrive before the POST's receipt has been persisted.
	// Return 503 in that window so the provider can resend the reference.
	var sending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE
		provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?)
		AND reply_state='in_flight')`, m.Provider, m.Tenant, m.App, m.Chat, m.Direct, m.Direct, m.Sender).Scan(&sending)
	if err == nil && sending {
		err = errors.New("reply binding in flight")
	}
	return "", err
}

func (s *store) settleDisabledChat(ctx context.Context, now time.Time) (bool, error) {
	// A reserved operation or partially processed cleanup may already have
	// reached ATO. Leave an auditable outcome without retrying the effect.
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET
		state=CASE WHEN state='pending' AND length(request)=0 THEN 'rejected' ELSE 'uncertain' END,
		outcome=CASE WHEN state='pending' AND length(request)=0 THEN 'chat_disabled' ELSE 'operation_unconfirmed' END,
		ambiguous=CASE WHEN state='pending' AND length(request)=0 THEN 0 ELSE 1 END, updated_at=?
		WHERE rowid=(SELECT rowid FROM jobs WHERE kind='chat' AND state IN ('pending','in_flight','retry')`+
		feishuJobOrder+` ORDER BY rowid LIMIT 1)`, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (h chatHost) NextTurn(ctx context.Context) (ChatTurnRecord, error) {
	return h.store.chatTurn(ctx, "")
}

func (s *store) chatTurn(ctx context.Context, key string) (ChatTurnRecord, error) {
	var c ChatTurnRecord
	var admittedAt int64
	var progress []byte
	err := s.db.QueryRowContext(ctx, `SELECT key,chat_scope,chat_previous,provider,tenant,app,message_id,chat_id,sender_id,
		direct,chat_prompt,admitted_at,request,conversation_id FROM jobs WHERE kind='chat' AND state='pending' AND (?='' OR key=?)`+feishuJobOrder+` ORDER BY rowid LIMIT 1`, key, key).
		Scan(&c.Key, &c.Scope, &c.Previous, &c.Provider, &c.Tenant, &c.App, &c.ID, &c.Chat, &c.Sender,
			&c.Direct, &c.Material, &admittedAt, &progress, &c.Conversation)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	c.AdmittedAt = time.UnixMilli(admittedAt)
	c.OperationStarted = string(progress) == operationStarted
	if !c.OperationStarted {
		c.CleanupProgress = progress
	}
	return c, err
}

// History selectors come from the same persisted turn as the row-order cutoff.
func (s *store) chatHistoryTurn(ctx context.Context, key string) (ChatTurnRecord, error) {
	var c ChatTurnRecord
	err := s.db.QueryRowContext(ctx, `SELECT key,conversation_id,chat_scope,chat_previous FROM jobs
		WHERE key=? AND chat_prompt<>''`, key).Scan(&c.Key, &c.Conversation, &c.Scope, &c.Previous)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return c, err
}

// RecentTurns returns newest-first history. Older journals without topics
// retain the explicit predecessor chain.
func (h chatHost) RecentTurns(ctx context.Context, turn ChatTurnRecord, since time.Time, limit int) ([]ChatExchange, error) {
	c, err := h.store.chatHistoryTurn(ctx, turn.Key)
	if err != nil || c.Key == "" {
		return nil, err
	}
	var history []ChatExchange
	cutoff := since.UnixMilli()
	if c.Conversation != "" {
		rows, err := h.store.db.QueryContext(ctx, `SELECT chat_prompt,chat_answer FROM jobs
			WHERE conversation_id=? AND chat_scope=? AND chat_prompt<>'' AND chat_answer<>'' AND admitted_at>=?
			AND rowid<(SELECT rowid FROM jobs WHERE key=?) ORDER BY rowid DESC LIMIT ?`,
			c.Conversation, c.Scope, cutoff, c.Key, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var t ChatExchange
			if err := rows.Scan(&t.Prompt, &t.Answer); err != nil {
				return nil, err
			}
			history = append(history, t)
		}
		return history, rows.Err()
	}
	previous := c.Previous
	for i := 0; i < limit && previous != ""; i++ {
		var t ChatExchange
		err := h.store.db.QueryRowContext(ctx, `SELECT chat_prompt,chat_answer,chat_previous FROM jobs
			WHERE key=? AND chat_scope=? AND chat_prompt<>'' AND admitted_at>=?`, previous, c.Scope, cutoff).
			Scan(&t.Prompt, &t.Answer, &previous)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if t.Answer != "" {
			history = append(history, t)
		}
	}
	return history, nil
}

func (h chatHost) RecordReply(ctx context.Context, key string, reply, state, code string, now time.Time) error {
	var replyState string
	if reply != "" {
		replyState = pending
	}
	return expectOne(h.store.db.ExecContext(ctx, `UPDATE jobs SET state=?,outcome=?,ambiguous=?,chat_answer=?,reply_text=?,reply_state=?,
		updated_at=? WHERE key=? AND kind='chat' AND state='pending'`,
		state, code, state == uncertain, reply, reply, replyState, now.UnixMilli(), key))
}

func (h chatHost) HandoffTask(ctx context.Context, key, repo, material, contextMessageID, answer string, now time.Time) error {
	c, routes, err := h.authorizedTurn(ctx, key)
	r, allowed := routes[repo]
	if err != nil {
		return err
	}
	if !allowed || !h.cfg.chatAccess.Actions || !validMaterial(material, maxTaskBytes) {
		return errChatScope
	}
	if op, raw, explicit := ChatOperationCommand(c.Material); explicit && h.cfg.chatAccess.Operations {
		args, err := OperationArguments([]byte(raw))
		requestedRepo, _ := args["repo"].(string)
		if op != ports.OpSubmit || err != nil || args["request"] != material || requestedRepo != repo ||
			len(args) > 2 || len(args) == 2 && args["repo"] != repo {
			return errChatScope
		}
	}
	m := c.ChatMessage.core()
	m.kind, m.material = "", material
	a, err := r.freezeWithChatResult(m)
	if err != nil {
		return err
	}
	return expectOne(h.store.db.ExecContext(ctx, `UPDATE jobs SET kind='',repo=?,project_id=?,route_node=?,request=?,notify=1,
		chat_answer=?,chat_context_message_id=?,updated_at=? WHERE key=? AND kind='chat' AND state='pending' AND length(request)=0`,
		a.repo, a.project, a.node, a.request, answer, contextMessageID, now.UnixMilli(), c.Key))
}

const operationStarted = "ato_operation_started_v1"

// Reserve before sending a write. After interruption, report uncertainty instead
// of applying another effect (including batch operations with nested receipts).
func (h chatHost) reserveOperation(ctx context.Context, key string) error {
	return expectOne(h.store.db.ExecContext(ctx, `UPDATE jobs SET request=? WHERE key=? AND kind='chat' AND state='pending' AND length(request)=0`, []byte(operationStarted), key))
}

func (h chatHost) SummaryRecords(ctx context.Context, turn ChatTurnRecord, since time.Time, limit int) ([]ChatSummaryRecord, error) {
	c, err := h.store.chatHistoryTurn(ctx, turn.Key)
	if err != nil || c.Key == "" {
		return nil, err
	}
	rows, err := h.store.db.QueryContext(ctx, `SELECT CASE WHEN f.items IS NULL THEN '[]' ELSE f.items END, j.message_id,
		CASE WHEN j.kind='' AND j.state IN ('submitted','dispatch_failed') THEN j.task_id ELSE '' END
		FROM jobs j LEFT JOIN feishu_summaries f ON f.key=j.key WHERE j.conversation_id=? AND j.chat_scope=?
		AND j.rowid<(SELECT rowid FROM jobs WHERE key=?)
		AND j.key NOT IN (SELECT latest.key FROM jobs latest WHERE latest.conversation_id=j.conversation_id
		  AND latest.chat_scope=j.chat_scope AND latest.chat_prompt<>'' AND latest.admitted_at>=?
		  AND latest.rowid<(SELECT rowid FROM jobs WHERE key=?) ORDER BY latest.rowid DESC LIMIT ?)
		AND (f.items IS NOT NULL OR j.kind='' AND j.state IN ('submitted','dispatch_failed') AND j.task_id<>'')
		ORDER BY j.rowid DESC LIMIT 12`, c.Conversation, c.Scope, c.Key, since.UnixMilli(), c.Key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []ChatSummaryRecord
	for rows.Next() {
		var record ChatSummaryRecord
		var items string
		if err := rows.Scan(&items, &record.MessageID, &record.TaskID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(items), &record.Items); err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, rows.Err()
}

func (h chatHost) AlternativeSources(ctx context.Context, turn ChatTurnRecord, label string) ([]ChatSource, error) {
	c, err := h.store.chatHistoryTurn(ctx, turn.Key)
	if err != nil || c.Key == "" {
		return nil, err
	}
	rows, err := h.store.db.QueryContext(ctx, `SELECT j.message_id,j.chat_prompt FROM jobs j JOIN feishu_summaries f ON f.key=j.key
		WHERE j.conversation_id=? AND j.chat_scope=? AND j.rowid<(SELECT rowid FROM jobs WHERE key=?)
		AND EXISTS (SELECT 1 FROM json_each(f.items) WHERE json_extract(value,'$.label')=?)
		ORDER BY j.rowid DESC LIMIT 2`, c.Conversation, c.Scope, c.Key, label)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []ChatSource
	for rows.Next() {
		var source ChatSource
		if err := rows.Scan(&source.MessageID, &source.Text); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, rows.Err()
}

func (h chatHost) DueCompletion(ctx context.Context, now time.Time) (ChatCompletionWatch, error) {
	c, err := h.store.chatCompletion(ctx, "", now)
	if err == nil && c.Key != "" {
		c.Authorized = h.cfg.chatPlacementAllowed(c.ChatMessage.core(), c.Scope, c.Repo, c.Project, c.node)
	}
	return c, err
}

func (s *store) chatCompletion(ctx context.Context, key string, now time.Time) (ChatCompletionWatch, error) {
	watch, err := readCompletionWatch(ctx, s.db, `AND ((?='' AND j.next_at<=?) OR j.key=?)
		AND NOT EXISTS (SELECT 1 FROM feishu_notice_receipts r WHERE r.task_id=j.task_id
			AND r.target=j.tenant||'/'||j.app||'/'||CASE WHEN j.direct=1 THEN j.sender_id ELSE j.chat_id END
			AND r.state IN ('uncertain','confirm_pending','sent') AND r.kind IN ('completed','stopped','failed'))
		ORDER BY j.next_at,j.key LIMIT 1`, key, now.UnixMilli(), key)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return watch, err
}

func readCompletionWatch(ctx context.Context, db rowReader, where string, args ...any) (ChatCompletionWatch, error) {
	var c ChatCompletionWatch
	var admittedAt int64
	err := db.QueryRowContext(ctx, `SELECT j.key,j.provider,j.tenant,j.app,COALESCE(draft.message_id,j.message_id),
		j.chat_id,j.sender_id,j.direct,j.chat_scope,j.repo,j.task_id,j.admitted_at,j.project_id,j.route_node,
		COALESCE(draft.parent_id,j.parent_id),COALESCE(draft.root_id,j.root_id)
		FROM jobs j LEFT JOIN jobs draft ON draft.kind='project_choice' AND draft.state='chosen' AND draft.explicit_id=j.key
		WHERE j.completion_state='pending' AND j.reply_state NOT IN ('pending','in_flight') `+where, args...).
		Scan(&c.Key, &c.Provider, &c.Tenant, &c.App, &c.ID, &c.Chat, &c.Sender, &c.Direct, &c.Scope, &c.Repo, &c.TaskID,
			&admittedAt, &c.Project, &c.node, &c.Parent, &c.Root)
	if err != nil {
		return ChatCompletionWatch{}, err
	}
	c.AdmittedAt = time.UnixMilli(admittedAt)
	return c, nil
}

func (h chatHost) DeferCompletion(ctx context.Context, key string, next time.Time) error {
	_, err := h.store.db.ExecContext(ctx, `UPDATE jobs SET next_at=? WHERE key=? AND completion_state='pending'`, next.UnixMilli(), key)
	return err
}

// Store the result and close the poll in the same transaction. Delivery uses
// the ordinary Feishu outbox and a distinct, stable UUID for this one reply.
func (h chatHost) RecordCompletion(ctx context.Context, watchKey, reply string, now time.Time) error {
	tx, err := h.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	c, err := readCompletionWatch(ctx, tx, `AND j.key=?`, watchKey)
	if errors.Is(err, sql.ErrNoRows) {
		return errChatScope
	}
	if err != nil {
		return err
	}
	state := "skipped"
	if reply != "" {
		if !h.cfg.chatPlacementAllowed(c.ChatMessage.core(), c.Scope, c.Repo, c.Project, c.node) {
			return errChatScope
		}
		key, err := completionReplyKey(c.Key)
		if err != nil {
			return err
		}
		m := c.ChatMessage
		m.Kind, m.Target = ChatCompletion, c.Key
		if err := insertAdmission(ctx, tx, admission{key: key, fingerprint: key, message: m.core(), repo: c.Repo,
			chatScope: c.Scope, project: c.Project, node: c.node}, now); err != nil {
			return err
		}
		if err := expectOne(tx.ExecContext(ctx, `UPDATE jobs SET state='done',task_id=?,reply_state='pending',reply_text=?
			WHERE key=? AND kind=? AND state='pending'`, c.TaskID, reply, key, ChatCompletion)); err != nil {
			return err
		}
		state = "queued"
	}
	if err := expectOne(tx.ExecContext(ctx, `UPDATE jobs SET completion_state=?,
		chat_answer=CASE WHEN ?<>'' THEN ? ELSE chat_answer END WHERE key=? AND completion_state='pending'`,
		state, reply, reply, c.Key)); err != nil {
		return err
	}
	return tx.Commit()
}

func completionReplyKey(key string) (string, error) {
	digest, err := contract.Digest([]string{"feishu-chat-completion", key})
	return webhookKeyPrefix + string(digest), err
}

// RecordCleanupList stores the exact selection together with the visible reply.
func (h chatHost) RecordCleanupList(ctx context.Context, key string, list []byte, reply string, now time.Time) error {
	return expectOne(h.store.db.ExecContext(ctx, `UPDATE jobs SET request=?,state='done',outcome='cleanup_list',
		chat_answer=?,reply_text=?,reply_state='pending',updated_at=? WHERE key=? AND kind='chat' AND state='pending'`,
		list, reply, reply, now.UnixMilli(), key))
}

func (h chatHost) CleanupList(ctx context.Context, c ChatTurnRecord) ([]byte, error) {
	var raw []byte
	err := h.store.db.QueryRowContext(ctx, `SELECT list.request FROM jobs AS turn JOIN jobs AS list ON list.key=turn.chat_previous
		WHERE turn.key=? AND turn.kind='chat' AND turn.chat_prompt<>''
		AND list.provider=turn.provider AND list.tenant=turn.tenant AND list.app=turn.app
		AND list.chat_id=turn.chat_id AND list.direct=turn.direct
		AND (list.chat_scope=turn.chat_scope OR (turn.direct=0 AND turn.parent_id=list.reply_id AND list.reply_id<>''))
		AND list.kind='chat' AND list.outcome='cleanup_list' AND list.reply_state='sent'`, c.Key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return raw, err
}

func (h chatHost) SaveCleanupProgress(ctx context.Context, key string, progress []byte) error {
	return expectOne(h.store.db.ExecContext(ctx, `UPDATE jobs SET request=? WHERE key=? AND kind='chat' AND state='pending' AND request<>?`, progress, key, []byte(operationStarted)))
}
