package webhook

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/webhook/feishusession"
)

// All three inbound queues use this fence so a delayed submit or chat turn
// cannot be overtaken by a later action within a persisted topic.
const feishuPreviousActive = `NOT EXISTS (
	SELECT 1 FROM jobs earlier WHERE earlier.conversation_id=jobs.conversation_id AND earlier.rowid<jobs.rowid
	AND earlier.conversation_id<>'' AND earlier.state IN ('pending','in_flight','retry'))`

const feishuJobOrder = ` AND (jobs.conversation_id='' OR ` + feishuPreviousActive + `)`

const addFeishuSessions = `
ALTER TABLE jobs ADD COLUMN conversation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN source_text TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN chat_context_message_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN association_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN input_receipt_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN input_receipt_revision INTEGER NOT NULL DEFAULT 0;
` + addFeishuPrincipal + `
CREATE INDEX feishu_session_jobs ON jobs(conversation_id,admitted_at,key) WHERE conversation_id<>'';
CREATE INDEX feishu_private_topic ON jobs(provider,tenant,app,chat_id,sender_id,direct,admitted_at)
    WHERE conversation_id<>'';
CREATE TABLE feishu_summaries (
	key TEXT PRIMARY KEY REFERENCES jobs(key),
	items TEXT NOT NULL
);
CREATE TABLE feishu_associations (
	id TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL,
	source_key TEXT NOT NULL REFERENCES jobs(key),
	task_id TEXT NOT NULL,
	repo TEXT NOT NULL,
	project_id TEXT NOT NULL DEFAULT '',
	route_node TEXT NOT NULL DEFAULT '',
	operator TEXT NOT NULL,
	service TEXT NOT NULL,
	can_query INTEGER NOT NULL,
	can_append INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX active_feishu_association ON feishu_associations(conversation_id,task_id) WHERE revoked_at=0;
CREATE INDEX feishu_input_receipts ON jobs(association_id,input_receipt_revision DESC) WHERE outcome='followup_input_stored';
CREATE TABLE feishu_notice_receipts (
	route_id TEXT NOT NULL,
	delivery_id TEXT NOT NULL,
	attempt_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	target TEXT NOT NULL,
	kind TEXT NOT NULL,
	message_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	PRIMARY KEY (route_id,delivery_id)
);
CREATE INDEX feishu_terminal_notice_receipt ON feishu_notice_receipts(task_id,target,kind,state);
PRAGMA user_version = 5;
`

const addFeishuPrincipal = "ALTER TABLE jobs ADD COLUMN ato_principal TEXT;"

// Migrate explicit references in the same verified provider namespace and
// chat history scope. Other legacy messages remain addressable by their old
// bindings and receive a topic only when used as the source of a new reply.
const backfillFeishuSessions = `
UPDATE jobs SET source_text=chat_prompt WHERE provider='feishu' AND chat_prompt<>'';
WITH RECURSIVE edges(child,parent) AS MATERIALIZED (
	SELECT j.key, p.key FROM jobs j JOIN jobs p ON p.key=j.chat_previous
	WHERE j.provider='feishu' AND p.provider=j.provider AND p.tenant=j.tenant AND p.app=j.app
	  AND p.chat_id=j.chat_id AND p.direct=j.direct AND p.sender_id=j.sender_id
	  AND p.chat_scope=j.chat_scope AND j.chat_scope<>'' AND p.rowid<j.rowid
	  AND (p.message_id IN (NULLIF(j.parent_id,''),NULLIF(j.root_id,'')) OR p.reply_state='sent'
	       AND p.reply_id IN (NULLIF(j.parent_id,''),NULLIF(j.root_id,'')))
), lineage(child,root) AS (
	SELECT e.parent,e.parent FROM edges e WHERE NOT EXISTS (SELECT 1 FROM edges p WHERE p.child=e.parent)
	UNION
	SELECT e.child,l.root FROM edges e JOIN lineage l ON e.parent=l.child
)
UPDATE jobs SET conversation_id='conv-' || substr(lineage.root,length('webhook-v1:')+1)
FROM lineage WHERE jobs.key=lineage.child;
`

const (
	newTopicCommand = "new_topic"
	followupCommand = "followup"
	followupDenied  = "当前会话无法操作该任务。"
)

func (cfg settings) followupRoutes(m message) projectGroup {
	if m.provider != "feishu" || m.app != cfg.feishu.app || m.tenant != cfg.feishu.tenant || m.sender == cfg.feishu.bot {
		return nil
	}
	if route, configured := cfg.routes[m.chat]; configured {
		if route.senders[m.sender] {
			return projectGroup{route.repo: route}
		}
		return nil
	}
	if m.direct {
		if group := cfg.groups[m.sender]; group != nil {
			return group
		}
		if route, configured := cfg.directRoutes[m.sender]; configured {
			return projectGroup{route.repo: route}
		}
	}
	return nil
}

func locateFeishuSession(ctx context.Context, tx *sql.Tx, m message, key string) (string, error) {
	if !m.threaded {
		return "", nil
	}
	if m.kind == newTopicCommand {
		return feishusession.ID(key), nil
	}
	const scope = `provider=? AND tenant=? AND app=? AND chat_id=? AND direct=? AND (?=0 OR sender_id=?) AND message_id<>?`
	args := []any{m.provider, m.tenant, m.app, m.chat, m.direct, m.direct, m.sender, m.id}
	for _, ref := range []string{m.parent, m.root} {
		if ref == "" {
			continue
		}
		var anchor, conversation string
		err := tx.QueryRowContext(ctx, `SELECT key,conversation_id FROM jobs WHERE `+scope+
			` AND kind<>'chat_completion' AND (message_id=? OR (reply_state='sent' AND reply_id=?)) ORDER BY rowid LIMIT 1`,
			append(args, ref, ref)...).Scan(&anchor, &conversation)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		if conversation == "" {
			conversation = feishusession.ID(anchor)
			_, err = tx.ExecContext(ctx, `UPDATE jobs SET conversation_id=? WHERE key=?`, conversation, anchor)
		}
		return conversation, err
	}
	if m.direct && m.parent == "" && m.root == "" {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT conversation_id FROM jobs WHERE `+scope+
			` AND conversation_id<>'' ORDER BY rowid DESC LIMIT 1`, args...).Scan(&current)
		if !errors.Is(err, sql.ErrNoRows) {
			return current, err
		}
	}
	if !m.direct && m.root != "" {
		root := m
		root.id = m.root
		rootKey, err := root.key()
		return feishusession.ID(rootKey), err
	}
	return feishusession.ID(key), nil
}
