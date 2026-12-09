package webhook

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type control struct {
	message
	key, repo, state, taskID string
	admittedAt               int64
	association, inputID     string
	inputRevision            ports.Revision
	project                  ports.ProjectID
	node                     string
}

func (s *store) dueControl(ctx context.Context, now time.Time) (control, error) {
	var c control
	err := s.db.QueryRowContext(ctx, `
SELECT key,provider,tenant,app,message_id,chat_id,sender_id,kind,repo,parent_id,root_id,explicit_id,direct,
       request,state,task_id,admitted_at,project_id,route_node,conversation_id,association_id,input_receipt_id,input_receipt_revision
FROM jobs WHERE kind<>'' AND kind<>'chat' AND state IN ('pending','in_flight') AND next_at<=?
AND ((kind<>'followup' AND association_id IN ('','none')) OR conversation_id='' OR `+feishuPreviousActive+`)
ORDER BY next_at,admitted_at,key LIMIT 1`, now.UnixMilli()).Scan(&c.key, &c.provider, &c.tenant, &c.app,
		&c.id, &c.chat, &c.sender, &c.kind, &c.repo, &c.parent, &c.root, &c.target, &c.direct,
		&c.material, &c.state, &c.taskID, &c.admittedAt, &c.project, &c.node, &c.conversation, &c.association, &c.inputID, &c.inputRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return control{}, nil
	}
	return c, err
}

// Resolve a standalone Feishu status query once at admission, before another sender
// or a newer task can change its meaning. Quoted and explicit queries keep
// their supplied references. A missing receipt uses the ordinary help reply.
func bindStandaloneStatus(ctx context.Context, tx *sql.Tx, m *message, repo string, project ports.ProjectID, node string) error {
	if m.provider != "feishu" || m.kind != statusCommand || m.target != "" || m.parent != "" || m.root != "" {
		return nil
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT task_id FROM jobs
WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND sender_id=? AND direct=?
 AND (?='' OR repo=?) AND project_id=? AND `+bindingPlacement+` AND kind='' AND task_id<>'' AND state IN ('submitted','dispatch_failed')
ORDER BY admitted_at DESC, rowid DESC LIMIT 1`,
		m.provider, m.tenant, m.app, m.chat, m.sender, m.direct, repo, repo, project, node, node).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		m.target = id
	}
	return err
}

type binding struct {
	taskID, state, replyState string
	nextAt                    int64
	issue                     ports.IssueID
	dispatch                  ports.DispatchID
}

func (b binding) accepted() bool {
	return (b.state == submitted || b.state == dispatchFailed || b.state == "done") && contract.ValidID(b.taskID, "task")
}

func (b binding) waiting() bool {
	return b.state == pending || b.state == retry || b.state == inFlight
}

// A successful status or input inherits the task selected by its direct parent
// or explicit ID. A pending control can delay a child but cannot select a task.
const referenceableJob = `(kind='' OR (kind='project_choice' AND state='chosen') OR (kind='chat_completion' AND state='done') OR (kind IN ('status','input') AND (
    state IN ('pending','in_flight') OR (state='done' AND
    (outcome IN ('status_read','input_stored') OR (outcome='status_surface' AND reply_state='sent'))))))`

// Project routes and node-pinned routes require the original placement.
const bindingPlacement = `((project_id='' AND ?='') OR route_node=?)`

// Explicit IDs resolve through the original submission. Additional messages
// in the same conversation must not make this lookup ambiguous.
func (s *store) bindings(ctx context.Context, c control, id string, explicit bool) ([]binding, error) {
	const scope = ` FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND repo=? AND project_id=? AND ` + bindingPlacement + ` AND (?=0 OR (direct=1 AND sender_id=?)) AND `
	args := []any{c.provider, c.tenant, c.app, c.chat, c.repo, c.project, c.node, c.node, c.direct, c.sender, id}
	query := "SELECT task_id,state,reply_state,next_at,issue_id,dispatch_id" + scope + `kind='' AND task_id=? AND state IN ('submitted','dispatch_failed')`
	if !explicit {
		// A choice links the original question and the bot's prompt to the
		// submission that won the transaction. Read its current receipt.
		query = `SELECT child.task_id,child.state,child.reply_state,child.next_at,child.issue_id,child.dispatch_id FROM (
			SELECT DISTINCT CASE WHEN kind IN ('project_choice','chat_completion') THEN explicit_id ELSE key END AS target` + scope +
			referenceableJob + ` AND (message_id=? OR (reply_id=? AND reply_state='sent'))
		) AS refs JOIN jobs AS child ON child.key=refs.target`
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, query+" LIMIT 2", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []binding
	for rows.Next() {
		var b binding
		if err := rows.Scan(&b.taskID, &b.state, &b.replyState, &b.nextAt, &b.issue, &b.dispatch); err != nil {
			return nil, err
		}
		matches = append(matches, b)
	}
	return matches, rows.Err()
}

func (s *store) deferControl(ctx context.Context, c control, next time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET next_at=? WHERE key=? AND state='pending'`, next.UnixMilli(), c.key)
	return expectOne(result, err)
}

// Freeze the selected task before the first POST. Restart recovery never
// resolves an interrupted append to a different target.
func (s *store) reserveInput(ctx context.Context, c control, now time.Time) error {
	result, err := s.db.ExecContext(ctx, `
UPDATE jobs SET state='in_flight',task_id=?,attempts=attempts+1,updated_at=?
WHERE key=? AND state=? AND (task_id='' OR task_id=?)`, c.taskID, now.UnixMilli(), c.key, c.state, c.taskID)
	return expectOne(result, err)
}

func (s *store) finishControl(ctx context.Context, c control, result controlResult, now time.Time) error {
	replyState := ""
	if result.text != "" || result.code == "status_surface" || result.code == "followup_status" {
		replyState = pending
	}
	written, err := s.db.ExecContext(ctx, `
UPDATE jobs SET state=?,outcome=?,task_id=?,ambiguous=?,request=X'',reply_state=?,reply_text=?,updated_at=?,input_receipt_id=?,input_receipt_revision=?
WHERE key=? AND state=?`, result.state, result.code, c.taskID, result.state == uncertain,
		replyState, result.text, now.UnixMilli(), c.inputID, c.inputRevision, c.key, c.state)
	return expectOne(written, err)
}

type replyIntent struct {
	message
	key, repo, text, taskID, outcome string
	chatScope                        string
	association, inputID, kind       string
	inputRevision                    ports.Revision
	project                          ports.ProjectID
	node                             string
}

func (s *store) dueReply(ctx context.Context) (replyIntent, error) {
	var r replyIntent
	// Base-version completion replies omitted the route placement. Resolve it
	// from the source watch recorded in explicit_id for every completion.
	err := s.db.QueryRowContext(ctx, `
SELECT r.key,r.provider,r.tenant,r.app,r.message_id,r.chat_id,r.sender_id,r.direct,r.repo,r.reply_text,r.task_id,r.outcome,
       COALESCE(source.project_id,r.project_id),COALESCE(source.route_node,r.route_node),
       CASE WHEN r.kind='chat_completion' THEN COALESCE(source.chat_scope,'')
            WHEN r.chat_prompt<>'' THEN r.chat_scope ELSE '' END, r.kind,
       r.conversation_id,r.association_id,r.input_receipt_id,r.input_receipt_revision
FROM jobs r LEFT JOIN jobs source ON r.kind='chat_completion' AND source.key=r.explicit_id
    AND source.completion_state='queued' AND source.kind='' AND source.task_id=r.task_id AND source.repo=r.repo
    AND source.chat_scope=r.chat_scope AND source.provider=r.provider AND source.tenant=r.tenant AND source.app=r.app
    AND source.chat_id=r.chat_id AND source.sender_id=r.sender_id AND source.direct=r.direct
WHERE r.reply_state='pending' ORDER BY r.updated_at,r.key LIMIT 1`).Scan(&r.key, &r.provider, &r.tenant,
		&r.app, &r.id, &r.chat, &r.sender, &r.direct, &r.repo, &r.text, &r.taskID, &r.outcome, &r.project, &r.node, &r.chatScope, &r.kind, &r.conversation, &r.association, &r.inputID, &r.inputRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return replyIntent{}, nil
	}
	return r, err
}

func (s *store) reserveReply(ctx context.Context, r replyIntent) error {
	result, err := s.db.ExecContext(ctx, `UPDATE jobs SET reply_state='in_flight' WHERE key=? AND reply_state='pending'`, r.key)
	return expectOne(result, err)
}

func (s *store) finishReply(ctx context.Context, r replyIntent, from, state, id string) error {
	result, err := s.db.ExecContext(ctx, `
UPDATE jobs SET reply_state=?,reply_id=?,reply_text='' WHERE key=? AND reply_state=?`, state, id, r.key, from)
	return expectOne(result, err)
}
