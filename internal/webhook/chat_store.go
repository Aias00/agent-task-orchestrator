package webhook

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
)

const (
	chatTurn         = "chat"
	chatCompletion   = "chat_completion"
	chatHistoryTurns = 5
	chatHistoryAge   = 7 * 24 * time.Hour
)

type queuedChat struct {
	message
	key, scope, previous string
	contextMessageID     string
	admittedAt           int64
	cleanupProgress      []byte
}

// Preserve ordinary replies to legacy jobs, but never treat a response to a
// conversational answer or its ATO action as implicit task input.
func (s *store) admitChat(ctx context.Context, m message, cfg *chatSettings, routes projectGroup, now time.Time) (legacy bool, err error) {
	scope, err := cfg.scope(m, routes)
	if err != nil {
		return false, err
	}
	key, err := m.key()
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if m.parent != "" && !(cfg.operations && isOperationCommand(m.material)) {
		if legacy, err := legacyChatParent(ctx, tx, m, routes); err != nil || legacy {
			return legacy, err
		}
	}

	previous, err := chatPredecessor(ctx, tx, m, scope, now)
	if err != nil {
		return false, err
	}
	if !m.chatFallback && previous == "" {
		return false, nil
	}

	a, err := (route{}).freeze(m)
	if err != nil {
		return false, err
	}
	a.chatScope = scope
	if err := insertAdmission(ctx, tx, a, now); err != nil {
		return false, err
	}
	// A conflict or redelivery never changes the first scope, input or link.
	_, err = tx.ExecContext(ctx, `UPDATE jobs SET chat_scope=?,chat_previous=?,chat_prompt=?,request=X''
		WHERE key=? AND kind='chat' AND chat_prompt=''`, scope, previous, m.material, key)
	if err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func legacyChatParent(ctx context.Context, tx *sql.Tx, m message, routes projectGroup) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT repo FROM jobs
		WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?)
		AND chat_prompt='' AND kind<>'chat_completion' AND (`+referenceableJob+` OR kind='project_choice')
		AND (message_id=? OR (reply_state='sent' AND reply_id=?))`,
		m.provider, m.tenant, m.app, m.chat, m.direct, m.direct, m.sender, m.parent, m.parent)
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

func chatPredecessor(ctx context.Context, tx *sql.Tx, m message, scope string, now time.Time) (string, error) {
	var key string
	cutoff := now.Add(-chatHistoryAge).UnixMilli()
	if m.parent == "" && m.root == "" {
		if m.threaded && !m.direct {
			return "", nil
		}
		err := tx.QueryRowContext(ctx, `SELECT key FROM jobs WHERE chat_scope=? AND chat_prompt<>''
			AND message_id<>? AND parent_id='' AND root_id='' AND admitted_at>=? ORDER BY rowid DESC LIMIT 1`,
			scope, m.id, cutoff).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return key, err
	}
	// A delivered list belongs to its group. Any routed member may select
	// from the exact quoted message, without sharing private chat history.
	if !m.direct && m.parent != "" {
		err := tx.QueryRowContext(ctx, `SELECT key FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND direct=0 AND kind='chat' AND outcome='cleanup_list' AND reply_state='sent' AND reply_id=? AND admitted_at>=?`, m.provider, m.tenant, m.app, m.chat, m.parent, cutoff).Scan(&key)
		if !errors.Is(err, sql.ErrNoRows) {
			return key, err
		}
	}
	if m.threaded {
		cutoff = 0
	}
	for _, ref := range []string{m.parent, m.root} {
		if ref == "" {
			continue
		}
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN kind='chat_completion' THEN explicit_id ELSE key END
			FROM jobs WHERE chat_scope=? AND admitted_at>=? AND message_id<>? AND
			(chat_prompt<>'' OR kind='chat_completion') AND
			(message_id=? OR (reply_id=? AND reply_state='sent'))
			ORDER BY rowid DESC LIMIT 1`, scope, cutoff, m.id, ref, ref).Scan(&key)
		if !errors.Is(err, sql.ErrNoRows) {
			return key, err
		}
	}
	// A callback may arrive before the POST's receipt has been persisted.
	// Return 503 in that window so the provider can resend the reference.
	var sending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE
		provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?)
		AND reply_state='in_flight')`, m.provider, m.tenant, m.app, m.chat, m.direct, m.direct, m.sender).Scan(&sending)
	if err == nil && sending {
		err = errors.New("reply binding in flight")
	}
	return "", err
}

func (s *store) nextChat(ctx context.Context) (queuedChat, error) {
	var c queuedChat
	err := s.db.QueryRowContext(ctx, `SELECT key,chat_scope,chat_previous,provider,tenant,app,message_id,chat_id,sender_id,
		direct,chat_prompt,admitted_at,request,conversation_id FROM jobs WHERE kind='chat' AND state='pending'`+feishuJobOrder+` ORDER BY rowid LIMIT 1`).
		Scan(&c.key, &c.scope, &c.previous, &c.provider, &c.tenant, &c.app, &c.id, &c.chat, &c.sender,
			&c.direct, &c.material, &c.admittedAt, &c.cleanupProgress, &c.conversation)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return c, err
}

func (s *store) chatHistory(ctx context.Context, c queuedChat) ([]chatLine, error) {
	type turn struct{ prompt, answer string }
	var history []turn
	cutoff := time.UnixMilli(c.admittedAt).Add(-chatHistoryAge).UnixMilli()
	if c.conversation != "" {
		rows, err := s.db.QueryContext(ctx, `SELECT chat_prompt,chat_answer FROM jobs
			WHERE conversation_id=? AND chat_scope=? AND chat_prompt<>'' AND chat_answer<>'' AND admitted_at>=?
			AND rowid<(SELECT rowid FROM jobs WHERE key=?) ORDER BY rowid DESC LIMIT ?`,
			c.conversation, c.scope, cutoff, c.key, chatHistoryTurns)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var t turn
			if err := rows.Scan(&t.prompt, &t.answer); err != nil {
				return nil, err
			}
			if !isOperationCommand(t.prompt) {
				history = append(history, t)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	previous := c.previous
	if c.conversation != "" {
		previous = ""
	}
	for i := 0; i < chatHistoryTurns && previous != ""; i++ {
		var t turn
		err := s.db.QueryRowContext(ctx, `SELECT chat_prompt,chat_answer,chat_previous FROM jobs
			WHERE key=? AND chat_scope=? AND chat_prompt<>'' AND admitted_at>=?`, previous, c.scope, cutoff).
			Scan(&t.prompt, &t.answer, &previous)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if t.answer != "" && !isOperationCommand(t.prompt) {
			history = append(history, t)
		}
	}
	slices.Reverse(history)
	lines := make([]chatLine, 0, 2*len(history)+2)
	for _, t := range history {
		lines = append(lines, chatLine{"user", t.prompt}, chatLine{"assistant", t.answer})
	}
	return lines, nil
}

func (s *store) finishChat(ctx context.Context, c queuedChat, reply, state, code string, now time.Time) error {
	var replyState string
	if reply != "" {
		replyState = pending
	}
	return expectOne(s.db.ExecContext(ctx, `UPDATE jobs SET state=?,outcome=?,chat_answer=?,reply_text=?,reply_state=?,
		updated_at=? WHERE key=? AND kind='chat' AND state='pending'`,
		state, code, reply, reply, replyState, now.UnixMilli(), c.key))
}

func (s *store) dispatchChat(ctx context.Context, c queuedChat, r route, material string, now time.Time) error {
	m := c.message
	m.kind, m.material = "", material
	a, err := r.freezeWithChatResult(m)
	if err != nil {
		return err
	}
	answer := "我已把这项请求交给 ATO 受理，稍后会在这里回复受理情况。"
	return expectOne(s.db.ExecContext(ctx, `UPDATE jobs SET kind='',repo=?,project_id=?,route_node=?,request=?,notify=1,
		chat_answer=?,chat_context_message_id=?,updated_at=? WHERE key=? AND kind='chat' AND state='pending'`,
		r.repo, a.project, a.node, a.request, answer, c.contextMessageID, now.UnixMilli(), c.key))
}

func completionReplyKey(key string) (string, error) {
	digest, err := contract.Digest([]string{"feishu-chat-completion", key})
	return webhookKeyPrefix + string(digest), err
}

const operationStarted = "ato_operation_started_v1"

// Reserve before sending a write. After interruption, report uncertainty instead
// of applying another effect (including batch operations with nested receipts).
func (s *store) reserveChatOperation(ctx context.Context, key string) error {
	return expectOne(s.db.ExecContext(ctx, `UPDATE jobs SET request=? WHERE key=? AND kind='chat' AND state='pending' AND length(request)=0`, []byte(operationStarted), key))
}
