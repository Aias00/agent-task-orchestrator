package webhook

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	_ "modernc.org/sqlite"
)

const (
	databaseName    = "webhook.sqlite3"
	databaseVersion = 5
	maxAttempts     = 6
)

const (
	pending        = "pending"
	inFlight       = "in_flight"
	retry          = "retry"
	submitted      = "submitted"
	dispatchFailed = "dispatch_failed"
	rejected       = "rejected"
	conflict       = "conflict"
	uncertain      = "uncertain"
)

const schemaV1 = `
CREATE TABLE destination (
    singleton INTEGER PRIMARY KEY CHECK (singleton=1),
    binding TEXT NOT NULL
);
CREATE TABLE jobs (
    key TEXT PRIMARY KEY,
    fingerprint TEXT NOT NULL,
    provider TEXT NOT NULL,
    tenant TEXT NOT NULL,
    app TEXT NOT NULL,
    message_id TEXT NOT NULL,
    chat_id TEXT NOT NULL,
    sender_id TEXT NOT NULL,
    request BLOB NOT NULL,
    state TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    ambiguous INTEGER NOT NULL DEFAULT 0,
    next_at INTEGER NOT NULL,
    admitted_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT '',
    conflict_count INTEGER NOT NULL DEFAULT 0,
    conflict_at INTEGER NOT NULL DEFAULT 0,
    conflict_fingerprint TEXT NOT NULL DEFAULT ''
);
CREATE INDEX work_due ON jobs(next_at, admitted_at, key)
    WHERE state IN ('pending', 'retry', 'in_flight');
CREATE INDEX recent_jobs ON jobs(admitted_at DESC, key);
PRAGMA user_version = 1;
`

const upgradeV2 = `
ALTER TABLE jobs ADD COLUMN kind TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN repo TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN parent_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN root_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN explicit_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN direct INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN notify INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN reply_state TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN reply_text TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN reply_id TEXT NOT NULL DEFAULT '';
UPDATE jobs SET repo=COALESCE(json_extract(CAST(request AS TEXT),'$.repo'),'');
CREATE INDEX source_binding ON jobs(provider,tenant,app,chat_id,repo,message_id);
CREATE INDEX receipt_binding ON jobs(provider,tenant,app,chat_id,repo,reply_id) WHERE reply_state='sent';
CREATE INDEX task_binding ON jobs(provider,tenant,app,chat_id,repo,task_id) WHERE kind='' AND state IN ('submitted','dispatch_failed');
CREATE INDEX reply_due ON jobs(updated_at,key) WHERE reply_state='pending';
CREATE INDEX sending_binding ON jobs(provider,tenant,app,chat_id,repo) WHERE reply_state='in_flight';
CREATE INDEX control_due ON jobs(next_at,admitted_at,key) WHERE kind<>'' AND state IN ('pending','in_flight');
DROP INDEX work_due;
CREATE INDEX work_due ON jobs(kind,next_at,admitted_at,key) WHERE state IN ('pending','retry','in_flight');
PRAGMA user_version = 2;
`

const addChatColumns = `
ALTER TABLE jobs ADD COLUMN chat_scope TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN chat_previous TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN chat_prompt TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN chat_answer TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN completion_state TEXT NOT NULL DEFAULT '';
CREATE INDEX chat_history ON jobs(chat_scope,admitted_at) WHERE chat_prompt<>'';
CREATE INDEX chat_completions ON jobs(next_at,key) WHERE completion_state='pending';
CREATE INDEX chosen_project_submission ON jobs(explicit_id) WHERE kind='project_choice' AND state='chosen';
`

const addProjectColumns = `
ALTER TABLE jobs ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN route_node TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN issue_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN dispatch_id TEXT NOT NULL DEFAULT '';
UPDATE jobs SET project_id=COALESCE(json_extract(CAST(request AS TEXT),'$.project_id'),''),
                route_node=COALESCE(json_extract(CAST(request AS TEXT),'$.node'),'')
WHERE kind='' AND json_valid(CAST(request AS TEXT));
-- Accepted project jobs in v2 have a root but lack the issue and dispatch
-- references. Recover them under the current route using the original keys.
UPDATE jobs SET state='retry', next_at=0
WHERE kind='' AND project_id<>'' AND state IN ('submitted','dispatch_failed');
`

type store struct {
	db                 *sql.DB
	lease              ports.FileLease
	notificationOutbox bool
}

func openStore(ctx context.Context, dir, endpoint, token string) (*store, error) {
	if err := privateDir(dir, true); err != nil {
		return nil, err
	}
	dir = filepath.Clean(dir)
	lease, err := (platform.Locks{}).Acquire(ctx, filepath.Join(dir, "serve.lock"), true)
	if err != nil {
		return nil, errors.New("cannot acquire webhook state lock")
	}
	db, err := openDB(dir, false)
	if err != nil {
		_ = lease.Release()
		return nil, err
	}
	s := &store{db: db, lease: lease}
	if err := s.initialize(ctx, endpoint, token); err != nil {
		_ = s.close()
		return nil, err
	}
	return s, nil
}

func (s *store) close() error {
	return errors.Join(s.db.Close(), s.lease.Release())
}

func privatePath(path string, dir bool) error {
	st, err := os.Lstat(path)
	if err != nil || st.Mode().Perm()&0077 != 0 ||
		(dir && !st.IsDir()) || (!dir && !st.Mode().IsRegular()) {
		return errors.New("webhook state requires an owner-only directory and regular owner-only database")
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || (!dir && stat.Nlink != 1) {
		return errors.New("webhook state must belong to the receiver user and database must have one link")
	}
	return nil
}

func privateDir(dir string, create bool) error {
	if !validStateDir(dir) {
		return errors.New("invalid webhook state directory")
	}
	dir = filepath.Clean(dir)
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return errors.New("cannot create webhook state directory")
		}
	}
	if err := privatePath(dir, true); err != nil {
		return err
	}
	if create {
		return syncDirectory(filepath.Dir(dir))
	}
	return nil
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.New("cannot open state directory for sync")
	}
	defer f.Close()
	if f.Sync() != nil {
		return errors.New("cannot sync state directory")
	}
	return nil
}

func openDB(dir string, readOnly bool) (*sql.DB, error) {
	path := filepath.Join(dir, databaseName)
	mode := "ro"
	pragmas := []string{"busy_timeout(500)"}
	if !readOnly {
		mode = "rw"
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			if f.Close() != nil {
				return nil, errors.New("cannot close webhook state database")
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, errors.New("cannot create webhook state database")
		}
		if err := syncDirectory(dir); err != nil {
			return nil, err
		}
		pragmas = append(pragmas, "journal_mode(DELETE)", "synchronous(EXTRA)", "fullfsync(ON)")
	}
	if err := privatePath(path, false); err != nil {
		return nil, err
	}
	query := url.Values{"mode": {mode}, "_pragma": pragmas}
	if !readOnly {
		query.Set("_txlock", "immediate")
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, errors.New("cannot open webhook state database")
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (s *store) initialize(ctx context.Context, endpoint, token string) error {
	binding, err := contract.Digest([]string{"ato-webhook-destination-v1", endpoint, token})
	if err != nil {
		return errors.New("invalid ATO destination")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return errors.New("cannot open webhook state transaction")
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return errors.New("cannot read webhook state version")
	}
	switch version {
	case 0:
		if _, err := tx.ExecContext(ctx, schemaV1); err != nil {
			return errors.New("cannot initialize webhook state")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO destination VALUES (1, ?)", binding); err != nil {
			return errors.New("cannot bind webhook state to ATO destination")
		}
	case 1, 2, 3, 4, databaseVersion:
		var old string
		if err := tx.QueryRowContext(ctx, "SELECT binding FROM destination WHERE singleton=1").Scan(&old); err != nil {
			return errors.New("cannot read webhook destination binding")
		}
		if old != string(binding) {
			return errors.New("ATO URL or credential differs from the existing webhook state binding")
		}
	default:
		return errors.New("unsupported webhook state version")
	}
	if version < 2 {
		if _, err := tx.ExecContext(ctx, upgradeV2); err != nil {
			return errors.New("cannot migrate webhook state to version 2")
		}
	}
	if version < 4 {
		// Two v3 releases added independent column sets. Detect the installed
		// sets so both can upgrade in place without dropping their journals.
		for _, extension := range []struct{ column, ddl string }{
			{"chat_scope", addChatColumns}, {"project_id", addProjectColumns},
		} {
			var installed bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('jobs') WHERE name=?)", extension.column).Scan(&installed); err != nil {
				return err
			}
			if !installed {
				if _, err := tx.ExecContext(ctx, extension.ddl); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 4"); err != nil {
			return err
		}
	}
	if version < 5 {
		if _, err := tx.ExecContext(ctx, addFeishuSessions+backfillFeishuSessions); err != nil {
			return errors.New("cannot migrate webhook Feishu session state to version 5")
		}
	} else {
		// Earlier version 5 stores may lack the reserved Feishu principal column.
		var installed bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('jobs') WHERE name='ato_principal')").Scan(&installed); err != nil {
			return errors.New("cannot read webhook Feishu session schema")
		}
		if !installed {
			if _, err := tx.ExecContext(ctx, addFeishuPrincipal); err != nil {
				return errors.New("cannot add webhook Feishu principal column")
			}
		}
	}
	// A previous process may have crossed the Feishu send boundary.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET reply_state='uncertain',reply_text='' WHERE reply_state='in_flight'`); err != nil {
		return errors.New("cannot reconcile interrupted webhook replies")
	}
	if tx.Commit() != nil {
		return errors.New("cannot commit webhook state initialization")
	}
	return nil
}

// The first admission owns the frozen request. A conflicting redelivery records
// a receipt in the same transaction without touching the original request.
func (s *store) admit(ctx context.Context, a admission, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := bindStandaloneStatus(ctx, tx, &a.message, a.repo, a.project, a.node); err != nil {
		return err
	}
	m := a.message
	if m.kind != "" && m.kind != statusCommand && m.target == "" && !m.direct {
		// Ordinary group replies carry material only when there's a possible
		// task reference, including a receipt currently crossing the send boundary.
		var relevant bool
		err := tx.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM jobs WHERE key=?) OR EXISTS(
  SELECT 1 FROM jobs WHERE provider=? AND tenant=? AND app=? AND chat_id=? AND repo=? AND project_id=? AND (project_id='' OR route_node=?) AND `+referenceableJob+` AND
    (message_id IN (?,?) OR (reply_id IN (?,?) AND reply_state='sent') OR reply_state='in_flight')
)`, a.key, m.provider, m.tenant, m.app, m.chat, a.repo, a.project, a.node, m.parent, m.root, m.parent, m.root).Scan(&relevant)
		if err != nil || !relevant {
			return err
		}
	}
	if err := insertAdmission(ctx, tx, a, now); err != nil {
		return err
	}
	if err := freezeFeishuAssociation(ctx, tx, a); err != nil {
		return err
	}
	return tx.Commit()
}

func insertAdmission(ctx context.Context, tx *sql.Tx, a admission, now time.Time) error {
	t := now.UnixMilli()
	m := a.message
	conversation, err := locateFeishuSession(ctx, tx, m, a.key)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO jobs (key,fingerprint,provider,tenant,app,message_id,chat_id,sender_id,request,state,next_at,admitted_at,updated_at,
                  kind,repo,parent_id,root_id,explicit_id,direct,notify,chat_scope,project_id,route_node,conversation_id,source_text)
VALUES (?,?,?,?,?,?,?,?,COALESCE(?,X''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(key) DO UPDATE SET conflict_count=jobs.conflict_count+1,
    conflict_at=excluded.admitted_at, conflict_fingerprint=excluded.fingerprint
WHERE jobs.fingerprint<>excluded.fingerprint`,
		a.key, a.fingerprint, m.provider, m.tenant, m.app, m.id, m.chat, m.sender, a.request, pending, t, t, t,
		m.kind, a.repo, m.parent, m.root, m.target, m.direct, a.notify, a.chatScope, a.project, a.node, conversation, m.source)
	if err != nil {
		return err
	}
	return saveFeishuSummary(ctx, tx, a)
}

type job struct {
	key        string
	request    []byte
	state      string
	attempts   int
	ambiguous  bool
	chatScope  string
	natural    bool
	message    message
	repo, node string
	project    ports.ProjectID
	issue      ports.IssueID
	dispatch   ports.DispatchID
	taskID     string
}

func (s *store) due(ctx context.Context, now time.Time) (job, error) {
	var j job
	err := s.db.QueryRowContext(ctx, `
SELECT key,request,state,attempts,ambiguous,provider,tenant,app,message_id,chat_id,sender_id,direct,repo,chat_scope,chat_prompt<>'',project_id,route_node,issue_id,dispatch_id,task_id FROM jobs
WHERE kind='' AND state IN ('pending','retry','in_flight') AND (state='in_flight' OR next_at<=?)`+feishuJobOrder+`
ORDER BY next_at,admitted_at,key LIMIT 1`, now.UnixMilli()).Scan(&j.key, &j.request, &j.state, &j.attempts, &j.ambiguous,
		&j.message.provider, &j.message.tenant, &j.message.app, &j.message.id, &j.message.chat, &j.message.sender, &j.message.direct, &j.repo, &j.chatScope, &j.natural, &j.project, &j.node, &j.issue, &j.dispatch, &j.taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return job{}, nil
	}
	return j, err
}

// The single server holds the stable inode lock for the worker's lifetime.
func (s *store) reserve(ctx context.Context, j job, now time.Time) error {
	t := now.UnixMilli()
	result, err := s.db.ExecContext(ctx, `
UPDATE jobs SET state=?, attempts=attempts+1, ambiguous=?, next_at=?, updated_at=?
WHERE key=? AND state=? AND attempts=?`,
		inFlight, j.ambiguous || j.state == inFlight, t, t, j.key, j.state, j.attempts)
	return expectOne(result, err)
}

func (s *store) settle(ctx context.Context, j job, result outcome, next, now time.Time) error {
	accepted := result.state == submitted || result.state == dispatchFailed
	report := accepted || (j.natural && result.state != retry)
	var reply string
	if accepted {
		message := "ATO 已受理任务 " + result.taskID + "。"
		if result.state == dispatchFailed {
			message = "ATO 已创建任务 " + result.taskID + "，启动失败。"
		}
		switch {
		case j.message.provider != "feishu":
			reply = message + "回复「状态」可查询。"
		case result.state == dispatchFailed:
			reply = message + "引用本条发送「状态」可查询。"
		default:
			reply = message + "单独发「状态」查你在此聊天最近受理的任务，引用本条查此任务。"
		}
	}
	if j.natural {
		switch result.state {
		case submitted:
			if j.project == "" && !s.notificationOutbox {
				reply = "ATO 已受理任务 " + result.taskID + "。有最终结果后我会在这里回复。"
			}
		case rejected, conflict:
			reply = "ATO 未受理这次任务。"
		case uncertain:
			reply = "暂时无法确认 ATO 是否已受理这次任务。"
		}
	}
	written, err := s.db.ExecContext(ctx, `
UPDATE jobs SET state=?, outcome=?, task_id=CASE WHEN ? THEN ? ELSE COALESCE(NULLIF(task_id,''), ?) END,
    reply_state=CASE WHEN notify=1 AND reply_state IN ('','pending') AND ? THEN 'pending' ELSE reply_state END,
    reply_text=CASE WHEN notify=1 AND reply_state IN ('','pending') AND ? THEN ? ELSE reply_text END,
    issue_id=COALESCE(NULLIF(?,''),issue_id), dispatch_id=COALESCE(NULLIF(?,''),dispatch_id),
    completion_state=CASE WHEN ? THEN 'pending' ELSE completion_state END,
    ambiguous=?, next_at=?, updated_at=?
WHERE key=? AND state=? AND attempts=?`, result.state, result.code, accepted, result.taskID, result.taskID,
		report, report, reply, result.issue, result.dispatch, !s.notificationOutbox && j.project == "" && j.chatScope != "" && result.state == submitted,
		result.ambiguous, next.UnixMilli(), now.UnixMilli(), j.key, inFlight, j.attempts)
	return expectOne(written, err)
}

func expectOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return errors.New("webhook job bookkeeping changed unexpectedly")
	}
	return nil
}

// Status is the operator view. Request bodies and credential bindings stay private.
type Status struct {
	Key           string           `json:"idempotency_key"`
	Provider      string           `json:"provider"`
	Tenant        string           `json:"tenant_key"`
	App           string           `json:"app_id"`
	MessageID     string           `json:"message_id"`
	ChatID        string           `json:"chat_id"`
	SenderID      string           `json:"sender_open_id"`
	State         string           `json:"state"`
	Attempts      int              `json:"attempts"`
	Ambiguous     bool             `json:"ambiguous"`
	TaskID        string           `json:"task_id,omitempty"`
	Outcome       string           `json:"outcome,omitempty"`
	AdmittedAt    int64            `json:"admitted_at_unix_ms"`
	UpdatedAt     int64            `json:"updated_at_unix_ms"`
	NextAttemptAt int64            `json:"next_attempt_at_unix_ms,omitempty"`
	ConflictCount int64            `json:"conflict_count"`
	ConflictAt    int64            `json:"last_conflict_at_unix_ms,omitempty"`
	Project       ports.ProjectID  `json:"project_id,omitempty"`
	Issue         ports.IssueID    `json:"issue_id,omitempty"`
	Dispatch      ports.DispatchID `json:"dispatch_id,omitempty"`
	Conversation  string           `json:"conversation_id,omitempty"`
	Kind          string           `json:"kind,omitempty"`
	ReplyState    string           `json:"reply_state,omitempty"`
	ReplyID       string           `json:"reply_message_id,omitempty"`
}

// ReadStatus returns the most recent 50 admissions or a single requested key.
func ReadStatus(ctx context.Context, dir, key string) ([]Status, error) {
	if key != "" && !contract.ValidRequestKey(key) {
		return nil, errors.New("invalid idempotency key")
	}
	if err := privateDir(dir, false); err != nil {
		return nil, err
	}
	db, err := openDB(filepath.Clean(dir), true)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || (version < 1 || version > databaseVersion) {
		return nil, errors.New("cannot read supported webhook state")
	}
	selectStatus := `
SELECT key,provider,tenant,app,message_id,chat_id,sender_id,state,attempts,ambiguous,task_id,outcome,
       admitted_at,updated_at,CASE WHEN state IN ('pending','retry') THEN next_at ELSE 0 END,conflict_count,conflict_at`
	if version == 1 {
		selectStatus += ", '', '', ''"
	} else {
		selectStatus += ", kind, reply_state, reply_id"
	}
	var projectColumns bool
	if version >= 3 {
		if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('jobs') WHERE name='project_id')").Scan(&projectColumns); err != nil {
			return nil, err
		}
	}
	if !projectColumns {
		selectStatus += ", '', '', ''"
	} else {
		selectStatus += ", project_id, issue_id, dispatch_id"
	}
	if version >= 5 {
		selectStatus += ", conversation_id FROM jobs"
	} else {
		selectStatus += ", '' FROM jobs"
	}
	var rows *sql.Rows
	if key == "" {
		rows, err = db.QueryContext(ctx, selectStatus+" ORDER BY admitted_at DESC,key LIMIT 50")
	} else {
		rows, err = db.QueryContext(ctx, selectStatus+" WHERE key=?", key)
	}
	if err != nil {
		return nil, errors.New("cannot query webhook status")
	}
	defer rows.Close()
	out := make([]Status, 0)
	for rows.Next() {
		var s Status
		if err := rows.Scan(&s.Key, &s.Provider, &s.Tenant, &s.App, &s.MessageID, &s.ChatID,
			&s.SenderID, &s.State, &s.Attempts, &s.Ambiguous, &s.TaskID, &s.Outcome,
			&s.AdmittedAt, &s.UpdatedAt, &s.NextAttemptAt, &s.ConflictCount, &s.ConflictAt,
			&s.Kind, &s.ReplyState, &s.ReplyID, &s.Project, &s.Issue, &s.Dispatch, &s.Conversation); err != nil {
			return nil, errors.New("cannot read webhook status record")
		}
		out = append(out, s)
	}
	if rows.Err() != nil {
		return nil, errors.New("cannot read webhook status")
	}
	return out, nil
}
