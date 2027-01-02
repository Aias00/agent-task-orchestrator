package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.Outbox = (*Local)(nil)

const claimLifetime = 60 * time.Second

var queueUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

const noticeSelect = `SELECT n.id,n.dedupe_key,n.task_id,n.kind,n.target_session,n.body,n.state,n.receipt_id,n.error,n.created_at,n.updated_at,
	n.delivery_json,t.origin_kind,t.origin_session_id,t.repo_root,t.repo_key,t.revision
	FROM notifications n JOIN tasks t ON t.id=n.task_id WHERE n.delivery_json IS NOT NULL`

type delivery struct {
	ParentRevision *ports.Revision    `json:"parent_claim_revision,omitempty"`
	Claim          string             `json:"claim,omitempty"`
	Attempt        string             `json:"attempt,omitempty"`
	Binding        ports.SHA256       `json:"binding,omitempty"`
	Wakeup         string             `json:"wakeup,omitempty"`
	Summary        *completionSummary `json:"completion_summary,omitempty"`
}

type noticeRow struct {
	ports.Notification
	delivery *delivery
	revision ports.Revision
}

func scanNotice(row scanner) (noticeRow, error) {
	var n noticeRow
	var created, updated float64
	var doc string
	if err := row.Scan(&n.ID, &n.DedupeKey, &n.TaskID, &n.Kind, &n.Target, &n.Body, &n.State, &n.ReceiptID, &n.Reason, &created, &updated, &doc,
		&n.Origin.Kind, &n.Origin.SessionID, &n.Repository.Root, &n.Repository.Key, &n.revision); err != nil {
		return n, err
	}
	n.CreatedAt = record.Time(created)
	n.UpdatedAt = record.Time(updated)
	var err error
	n.delivery, err = record.Decode[*delivery](doc)
	if n.State == ports.NoticeClaimed {
		n.ReceiptID = nil
	}
	return n, err
}

func noticeByID(ctx context.Context, tx *sql.Tx, id ports.NoticeID) (*noticeRow, error) {
	n, err := scanNotice(tx.QueryRowContext(ctx, noticeSelect+" AND n.id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &n, err
}

func enqueueConfirmedStop(ctx context.Context, tx *sql.Tx, t taskRow, state string) error {
	if state != "stopped" || t.Summary.State == "stopped" || t.Origin.Kind != "codex" || t.Origin.SessionID == nil || *t.Origin.SessionID == "" {
		return nil
	}
	id := t.Summary.Task.ID
	key := "stopped:" + string(id)
	subject := "ATO 任务 " + string(id)
	if t.active != nil {
		key += ":" + string(*t.active)
		subject += " 的运行 " + string(*t.active)
	}
	return insertNotice(ctx, tx, ports.Notification{
		TaskID: id, Kind: ports.NoticeStopped, Target: t.Origin.SessionID,
		DedupeKey: key, Body: subject + " 已确认停止。可用 ato status " + string(id) + " 查看验收和交付状态。",
	})
}

func knownNotice(kind ports.NoticeKind) bool {
	switch kind {
	case ports.NoticeProgress, ports.NoticeCompletion, ports.NoticeCompletionSummary, ports.NoticeStopped, ports.NoticeFailure, ports.NoticeQuestion, ports.NoticeWatchdog, ports.NoticeParent, ports.NoticeParentBlocked, ports.NoticeParentInput, ports.NoticeFollowUp:
		return true
	}
	return false
}

func sameNotice(x, y ports.Notification) bool {
	return x.ID == y.ID && x.DedupeKey == y.DedupeKey && x.TaskID == y.TaskID && x.Kind == y.Kind && x.Body == y.Body && record.Equal(x.Target, y.Target)
}

func (s *Local) noticeBinding(n noticeRow) (ports.SHA256, error) {
	if s.codec == nil {
		return "", record.Error(ports.ErrInvalidJSON)
	}
	fields := []any{n.ID, n.TaskID, n.Kind, n.DedupeKey, n.Target, n.Body, n.Origin.Kind, n.Origin.SessionID, n.Repository.Root, n.Repository.Key}
	if n.delivery != nil && n.delivery.Wakeup != "" {
		fields = append(fields, n.delivery.Wakeup)
	}
	data, err := record.JSON(fields)
	if err != nil {
		return "", err
	}
	canon, err := s.codec.CanonicalJSON(record.Document(data))
	if err != nil {
		return "", err
	}
	return record.Digest(canon), nil
}

func insertNotice(ctx context.Context, tx *sql.Tx, n ports.Notification) error {
	if !knownNotice(n.Kind) || n.DedupeKey == "" || n.TaskID == "" {
		return record.Error(ports.ErrUsage)
	}
	if n.State == "" {
		n.State = ports.NoticePending
	}
	switch n.State {
	case ports.NoticePending, ports.NoticeMuted, ports.NoticeCancelled, ports.NoticeUnsupported:
	default:
		return record.Error(ports.ErrUsage)
	}
	if n.State == ports.NoticePending {
		muted, err := failureNoticeMuted(ctx, tx, n)
		if err != nil {
			return err
		}
		if muted {
			n.State, n.Reason = ports.NoticeMuted, new(ports.TaskFailureMuted)
		}
	}
	if n.ID == "" {
		id, err := record.ID("notice")
		if err != nil {
			return err
		}
		n.ID = ports.NoticeID(id)
	}
	now := record.Now()
	inserted, err := tx.ExecContext(ctx, `INSERT INTO notifications(id,dedupe_key,task_id,kind,target_session,body,state,error,created_at,updated_at,delivery_json)
		VALUES(?,?,?,?,?,?,?,?,?,?,'{}') ON CONFLICT(dedupe_key) DO NOTHING`, n.ID, n.DedupeKey, n.TaskID, n.Kind, n.Target, n.Body, n.State, n.Reason, now, now)
	if err != nil {
		return err
	}
	var task ports.TaskID
	var kind ports.NoticeKind
	var target *string
	var body string
	if err = tx.QueryRowContext(ctx, "SELECT task_id,kind,target_session,body FROM notifications WHERE dedupe_key=?", n.DedupeKey).Scan(&task, &kind, &target, &body); err != nil {
		return err
	}
	if task != n.TaskID || kind != n.Kind || body != n.Body || !record.Equal(target, n.Target) {
		return record.Error(ports.ErrRequestConflict)
	}
	changed, err := inserted.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 1 {
		detail := map[string]any{"notice_id": n.ID, "state": n.State}
		if n.Category != "" {
			detail["category"] = n.Category
		}
		facts, err := record.JSON(detail)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'notification_enqueued',?,?)`, n.TaskID, facts, now)
		return err
	}
	return nil
}

func (s *Local) Enqueue(ctx context.Context, n ports.Notification) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if n.Kind == ports.NoticeProgress {
			window := ports.ProgressWindow(n.DedupeKey)
			var exists bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifications
				WHERE task_id=? AND kind=? AND (dedupe_key=? OR substr(dedupe_key,1,length(?)+1)=?||':'))`,
				n.TaskID, n.Kind, window, window, window).Scan(&exists)
			if err != nil || exists {
				return err
			}
		}
		return insertNotice(ctx, tx, n)
	})
}

func (s *Local) Pending(ctx context.Context) (out []ports.Notification, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, e := readRows(ctx, tx, scanNotice, noticeSelect+` AND t.origin_kind<>'workflow' AND
			(n.state='pending' OR (n.state='claimed' AND n.updated_at<?)) ORDER BY n.created_at,n.rowid`, record.Now()-claimLifetime.Seconds())
		for _, row := range rows {
			out = append(out, row.Notification)
		}
		return e
	})
	return
}

// The question ledger, not the optional stage projection, owns the answer.
// Some review failures never opened a budget question and remain deliverable.
func answeredReviewNotice(ctx context.Context, tx *sql.Tx, row *noticeRow) (bool, error) {
	if row.Kind != ports.NoticeFailure {
		return false, nil
	}
	run, ok := strings.CutPrefix(row.DedupeKey, "failure:"+string(row.TaskID)+":")
	if !ok || run == "" {
		return false, nil
	}
	return reviewBudgetClosed(ctx, tx, row.TaskID, ports.RunID(run))
}

func reviewBudgetClosed(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID) (bool, error) {
	var closed bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT q.state<>'open' FROM tasks t
		JOIN events e ON e.task_id=t.id AND e.run_id=t.active_run_id
		JOIN questions q ON q.task_id=t.id AND q.id=json_extract(e.detail_json,'$.request_id')
		WHERE t.id=? AND t.active_run_id=? AND t.reason='REVIEW_CHANGES_REQUESTED' AND e.kind='question_opened' AND q.kind=?
		ORDER BY e.id DESC LIMIT 1),0)`, id, run, ports.ReviewBudgetQuestion).Scan(&closed)
	return closed, err
}

func (s *Local) Claim(ctx context.Context, n ports.Notification) (out *ports.NoticeClaim, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		row, e := noticeByID(ctx, tx, n.ID)
		if e != nil {
			return e
		}
		if row == nil || !sameNotice(n, row.Notification) || row.Origin.Kind == "workflow" || !knownNotice(row.Kind) {
			return nil
		}
		if row.State != ports.NoticePending && !(row.State == ports.NoticeClaimed && now.After(row.UpdatedAt.Add(claimLifetime))) {
			return nil
		}
		if answered, err := answeredReviewNotice(ctx, tx, row); err != nil {
			return err
		} else if answered {
			return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, new(ports.ErrorCode("QUESTION_NOT_OPEN")))
		}
		token, e := record.ID("claim")
		if e != nil {
			return e
		}
		binding, e := s.noticeBinding(*row)
		if e != nil {
			return e
		}
		d := delivery{Claim: token, Binding: binding}
		// Keep signal deduplication independent of unrelated revisions,
		// but never send a claim made against an older member snapshot.
		if parentException(row.Kind) {
			d.ParentRevision = &row.revision
		}
		if row.delivery != nil {
			d.Summary = row.delivery.Summary
		}
		doc, e := record.JSON(d)
		if e != nil {
			return e
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='claimed',receipt_id=NULL,error=NULL,updated_at=?,delivery_json=? WHERE id=? AND state=?`,
			record.Unix(now), doc, n.ID, row.State); e != nil {
			return e
		}
		row.State = ports.NoticeClaimed
		row.UpdatedAt = now
		row.ReceiptID = nil
		row.Reason = nil
		out = &ports.NoticeClaim{Notice: row.Notification, Token: token, Binding: binding, ExpiresAt: now.Add(claimLifetime)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return
}

func (s *Local) validClaim(row *noticeRow, c ports.NoticeClaim, now time.Time) (bool, error) {
	if row == nil || row.State != ports.NoticeClaimed || row.delivery == nil || !sameNotice(c.Notice, row.Notification) || c.Token == "" ||
		now.After(row.UpdatedAt.Add(claimLifetime)) {
		return false, nil
	}
	binding, err := s.noticeBinding(*row)
	return *row.delivery == (delivery{Claim: c.Token, Binding: c.Binding, Summary: row.delivery.Summary, ParentRevision: row.delivery.ParentRevision}) && c.Binding == binding, err
}

// LocalOutbox reuses an open workflow ledger for notices that need a parent fence.
type LocalOutbox struct {
	*Local
	Parents *Parents
}

func (s *Local) Begin(ctx context.Context, c ports.NoticeClaim, w *ports.ParentNoticeWitness) (*ports.NoticeAttempt, error) {
	return (LocalOutbox{Local: s}).Begin(ctx, c, w)
}

func (s LocalOutbox) Begin(ctx context.Context, c ports.NoticeClaim, w *ports.ParentNoticeWitness) (out *ports.NoticeAttempt, err error) {
	exception := parentException(c.Notice.Kind)
	if !exception {
		if c.Notice.Kind != ports.NoticeParent {
			return s.beginNotice(ctx, c, false, nil)
		}
		if c.Token == "" {
			return nil, nil
		}
		if w != nil && (w.ParentID == "" || w.FinalID != c.Notice.TaskID || c.Notice.Target == nil || *c.Notice.Target != w.Target ||
			c.Notice.DedupeKey != "task-completed:"+string(w.ParentID)+":"+string(w.Commit)) {
			return nil, record.Error(ports.ErrBindingChanged)
		}
	}
	parents := s.Parents
	if parents == nil {
		parents, err = OpenParents(ctx, s.path, s.codec, false)
		if err != nil {
			return nil, err
		}
		defer parents.Close()
	}
	if exception {
		found := false
		err = parents.withParentNotice(ctx, c.Notice.TaskID, func(p record.Parent, child ports.ChildSnapshot) error {
			found = true
			target := parentNoticeTarget(p)
			if target == nil || !record.Equal(target, c.Notice.Target) {
				return s.cancelParentException(ctx, c)
			}
			var e error
			out, e = s.beginNotice(ctx, c, false, func(tx *sql.Tx, row *noticeRow) (bool, error) {
				signal, err := s.parentExceptionNotice(ctx, tx, p, child, row.Kind, *target)
				if err == nil && c.ControllerWakeup && row.Kind == ports.NoticeParentBlocked && signal.category != ports.NoticeDecisionCategory &&
					signal.key != "" && signal.key == row.DedupeKey {
					open, err := memberQuestionOpen(ctx, tx, child)
					if err != nil {
						return false, err
					}
					if !open {
						// Reuse the member facts read under both ledgers' fences.
						p.FollowThroughFacts = map[ports.TaskID]record.FollowThroughFacts{child.Task.ID: {HostCheck: signal.hostCheck}}
						row.delivery.Wakeup = p.MemberWakeup(row.Kind, child.Task.ID, child.RunID, child.Generation, "", time.Now())
					}
				}
				return signal.key != "" && (signal.key == row.DedupeKey ||
					signal.legacy == row.DedupeKey && !row.CreatedAt.Before(record.Time(signal.legacySince))), err
			})
			return e
		})
		if err == nil && !found {
			err = s.cancelParentException(ctx, c)
		}
		if out != nil {
			return out, nil
		}
		return
	}
	if w != nil {
		l, e := parents.AcquireParentLease(ctx, w.ParentID, false)
		if record.Is(e, ports.ErrBusy) {
			_, e = s.DisposeBeforeSend(ctx, c, ports.NoticePending, nil)
			return nil, e
		}
		if e != nil {
			return nil, e
		}
		defer l.Release()
	}
	cancelCompletion := func() error {
		code := ports.ErrorCode("PARENT_TASK_NOT_COMPLETED")
		_, e := s.DisposeBeforeSend(ctx, c, ports.NoticeCancelled, &code)
		return e
	}
	// Keep the parent checkpoint and STOP stable through the outbox decision.
	err = parents.write(ctx, func(tx *sql.Tx) error {
		p, e := parents.parentForNotice(ctx, tx, c.Notice.TaskID)
		if e != nil {
			return e
		}
		target := parentNoticeTarget(p)
		if target == nil || !record.Equal(target, c.Notice.Target) || p.Final.Task.ID != c.Notice.TaskID {
			return cancelCompletion()
		}
		if p.Status == "notifying" || p.Status == "reconciling" {
			_, e = s.DisposeBeforeSend(ctx, c, ports.NoticePending, nil)
			return e
		}
		product := record.Get[record.Object](p.State, "product")
		commit := record.Get[ports.GitOID](product, "commit")
		if p.Status != "completed" || p.Final.State != "passed" || p.Final.Artifact == nil ||
			commit == "" || p.Final.Artifact.Commit != commit ||
			c.Notice.DedupeKey != "task-completed:"+string(p.Task.ID)+":"+string(commit) {
			return cancelCompletion()
		}
		current := w != nil && w.ParentID == p.Task.ID && w.Epoch == p.Epoch
		out, e = s.beginNotice(ctx, c, current, nil)
		return e
	})
	if out != nil {
		// The task ledger committed the send intent. The parent transaction
		// only fenced reads, so its close result cannot undo that intent.
		return out, nil
	}
	return
}

func (s *Local) cancelParentException(ctx context.Context, c ports.NoticeClaim) error {
	code := ports.ErrorCode("PARENT_EXCEPTION_INACTIVE")
	_, err := s.DisposeBeforeSend(ctx, c, ports.NoticeCancelled, &code)
	return err
}

func (s *Local) beginNotice(ctx context.Context, c ports.NoticeClaim, parentCurrent bool, currentException func(*sql.Tx, *noticeRow) (bool, error)) (out *ports.NoticeAttempt, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		row, e := noticeByID(ctx, tx, c.Notice.ID)
		if e != nil {
			return e
		}
		valid, e := s.validClaim(row, c, now)
		if e != nil || !valid {
			return e
		}
		if row.Target == nil || !queueUUID.MatchString(*row.Target) || !knownNotice(row.Kind) {
			return nil
		}
		body := row.Body
		if row.Kind == ports.NoticeParent {
			if row.Origin.Kind != "child_task" {
				return nil
			}
			var stopped bool
			var status ports.TaskState
			if e = tx.QueryRowContext(ctx, "SELECT stop_requested,status FROM tasks WHERE id=?", row.TaskID).Scan(&stopped, &status); e != nil {
				return e
			}
			if stopped {
				code := ports.ErrorCode("PARENT_TASK_NOT_COMPLETED")
				return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, &code)
			}
			if !parentCurrent || status != "completed" {
				return s.disposeNotice(ctx, tx, row, ports.NoticePending, nil)
			}
		} else if parentException(row.Kind) {
			if currentException == nil {
				return record.Error(ports.ErrBindingChanged)
			}
			current, e := currentException(tx, row)
			if e != nil {
				return e
			}
			if current && row.delivery.ParentRevision != nil && *row.delivery.ParentRevision != row.revision {
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='cancelled',error='PARENT_EXCEPTION_STALE',updated_at=?,delivery_json='{}' WHERE id=? AND state='claimed'`, record.Unix(now), row.ID)
			}
			if !current {
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='cancelled',error='PARENT_EXCEPTION_INACTIVE',updated_at=?,delivery_json='{}' WHERE id=? AND state='claimed'`, record.Unix(now), row.ID)
			}
		} else if row.Origin.Kind != "codex" || !record.Equal(row.Origin.SessionID, row.Target) {
			return nil
		}
		muted, e := failureNoticeMuted(ctx, tx, row.Notification)
		if e != nil {
			return e
		}
		if muted {
			return s.disposeNotice(ctx, tx, row, ports.NoticeMuted, new(ports.TaskFailureMuted))
		}
		if row.Kind == ports.NoticeFollowUp {
			current, due, err := s.followThroughCurrent(ctx, tx, row, now, c)
			if err != nil {
				return err
			}
			if !current {
				return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, new(ports.ErrorCode("NOTICE_NOT_CURRENT")))
			}
			if !due {
				// The channel or policy moved the deadline. Keep this row
				// eligible under its original deduplication key.
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='pending',error=NULL,updated_at=?,
					delivery_json='{}' WHERE id=? AND state='claimed'`, record.Unix(now), row.ID)
			}
		}
		if row.Kind == ports.NoticeProgress {
			var run ports.RunID
			if e = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT r.id FROM tasks t JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
				WHERE t.id=? AND t.status='running' AND t.stop_requested=0 AND r.phase='running'
				AND COALESCE(json_extract(t.stage_json,'$.transport_recovery.state'),'') NOT IN ('scheduled','retrying')), '')`, row.TaskID).Scan(&run); e != nil {
				return e
			}
			subject, _ := ports.ProgressSubject(row.DedupeKey, now)
			if run == "" || subject != string(run) {
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='cancelled',error='PROGRESS_RUN_INACTIVE',updated_at=?,delivery_json='{}' WHERE id=? AND state='claimed'`, record.Unix(now), row.ID)
			}
			if checkpoint := ports.ProgressMilestone(row.DedupeKey); checkpoint != "" {
				current, e := progressCheckpointCurrent(ctx, tx, row.TaskID, run, checkpoint, c.ProgressModeSource == ports.NotificationLegacyDefault)
				if e != nil {
					return e
				}
				if !current {
					return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, new(ports.ErrorCode("PROGRESS_CHECKPOINT_CHANGED")))
				}
			}
		}
		if row.Kind == ports.NoticeCompletion || row.Kind == ports.NoticeStopped {
			prefix := string(row.Kind) + ":" + string(row.TaskID)
			if strings.HasPrefix(row.DedupeKey, prefix+":") || row.DedupeKey == prefix {
				state := "completed"
				if row.Kind == ports.NoticeStopped {
					state = "stopped"
				}
				t, err := s.task(ctx, tx, row.TaskID)
				if err != nil {
					return err
				}
				key := prefix
				if t.active != nil {
					key += ":" + string(*t.active)
				}
				if row.Kind == ports.NoticeCompletion && resultReady(t) {
					o, revision, err := s.completionOutcome(ctx, tx, t)
					if err != nil {
						return err
					}
					key = completionNoticeKey(row.TaskID, *t.active, revision)
					body = completionNoticeBody(o, row.TaskID, *t.active)
					if revision == 0 && o.Manual == ports.NoticeStepPassed {
						key = "" // A legacy prompt can have an acceptance without an event.
					}
				}
				if t.Summary.State != ports.TaskState(state) || row.DedupeKey != key || row.Kind == ports.NoticeCompletion && t.Stop {
					return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, new(ports.ErrorCode("TERMINAL_NOTICE_INACTIVE")))
				}
			}
		}
		if row.Kind == ports.NoticeFailure && strings.HasPrefix(row.DedupeKey, "failure:"+string(row.TaskID)+":") {
			var current bool
			e = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM tasks t JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
				JOIN notifications n ON n.id=? AND n.task_id=t.id
				WHERE t.id=? AND t.status IN ('blocked','failed') AND NOT t.stop_requested
				AND r.outcome=t.status AND r.error_code IS t.reason AND n.created_at>=r.settled_at
				AND (n.dedupe_key='failure:'||t.id||':'||r.id OR n.dedupe_key=(
					SELECT 'failure:'||e.task_id||':'||json_extract(e.detail_json,'$.fingerprint')
					FROM events e WHERE e.task_id=t.id AND e.run_id=r.id AND e.kind IN ('worker_failure_evidence','runtime_incident')
					AND length(json_extract(e.detail_json,'$.fingerprint'))=64 ORDER BY e.id DESC LIMIT 1)))`,
				row.ID, row.TaskID).Scan(&current)
			if e != nil {
				return e
			}
			if !current {
				return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, new(ports.ErrorCode("FAILURE_INACTIVE")))
			}
			if answered, err := answeredReviewNotice(ctx, tx, row); err != nil {
				return err
			} else if answered {
				return s.disposeNotice(ctx, tx, row, ports.NoticeCancelled, new(ports.ErrorCode("QUESTION_NOT_OPEN")))
			}
		}
		if row.Kind == ports.NoticeQuestion {
			var open bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM questions q JOIN tasks t ON t.id=q.task_id
				WHERE q.id=? AND q.task_id=? AND q.state='open' AND t.stop_requested=0)`, strings.TrimPrefix(row.DedupeKey, "question:"), row.TaskID).Scan(&open); e != nil {
				return e
			}
			if !open {
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='cancelled',error='QUESTION_NOT_OPEN',updated_at=?,delivery_json='{}' WHERE id=? AND state='claimed'`, record.Unix(now), row.ID)
			}
		}
		if row.Kind == ports.NoticeWatchdog {
			var current bool
			e = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM watchdog_alerts a JOIN watchdog_state w ON w.task_id=a.task_id
				JOIN tasks t ON t.id=a.task_id
				WHERE a.task_id=? AND 'watchdog:'||a.id=? AND a.state='active'
				AND a.run_id IS w.run_id AND a.run_id IS t.active_run_id
				AND w.revision=t.revision AND a.last_seen=w.sampled_at AND t.stop_requested=0
				AND json_valid(w.metrics_json) AND COALESCE(json_extract(w.metrics_json,'$.sample_unavailable'),0)=0)`,
				row.TaskID, row.DedupeKey).Scan(&current)
			if e != nil {
				return e
			}
			if !current {
				// The next sample can revalidate this alert. No send intent exists
				// yet, so release the claim without consuming the dedupe key.
				return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='pending',error=NULL,updated_at=?,delivery_json='{}' WHERE id=? AND state='claimed'`, record.Unix(now), row.ID)
			}
		}
		if row.Kind == ports.NoticeWatchdog || row.Kind == ports.NoticeFailure && strings.HasPrefix(row.DedupeKey, "failure:"+string(row.TaskID)+":") {
			competing, e := s.competingIntervention(ctx, tx, row)
			if e != nil {
				return e
			}
			if competing != nil {
				var reason *ports.ErrorCode
				if *competing == ports.NoticeCancelled {
					reason = new(ports.ErrorCode("ORIGIN_PREFERRED"))
				}
				return s.disposeNotice(ctx, tx, row, *competing, reason)
			}
		}
		if coalesced, e := s.coalesceRetryNotice(ctx, tx, *row); e != nil || coalesced {
			return e
		}
		if c.ControllerWakeup && (row.Kind == ports.NoticeFailure || row.Kind == ports.NoticeWatchdog) {
			task, err := s.task(ctx, tx, row.TaskID)
			if err != nil {
				return err
			}
			current, err := s.followThroughForNotice(ctx, tx, task, now, row.ID)
			if err != nil {
				return err
			}
			if current != nil {
				row.delivery.Wakeup = record.ControllerWakeup(*current, row.Kind)
			}
		}
		id, e := record.ID("claim")
		if e != nil {
			return e
		}
		binding := c.Binding
		if body != row.Body || row.delivery.Wakeup != "" {
			row.Body = body
			binding, e = s.noticeBinding(*row)
			if e != nil {
				return e
			}
		}
		doc, e := record.JSON(delivery{Attempt: id, Binding: binding, Wakeup: row.delivery.Wakeup})
		if e != nil {
			return e
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='unknown',error='DELIVERY_UNCONFIRMED',updated_at=?,delivery_json=?,body=? WHERE id=? AND state='claimed'`, record.Unix(now), doc, body, row.ID); e != nil {
			return e
		}
		if _, err := s.event(ctx, tx, row.TaskID, nil, "notification_dispatch_intent", map[string]any{"notice_id": row.ID, "state": "unknown"}); err != nil {
			return err
		}
		row.State = ports.NoticeUnknown
		reason := ports.ErrorCode("DELIVERY_UNCONFIRMED")
		row.Reason = &reason
		row.UpdatedAt = now
		out = &ports.NoticeAttempt{Notice: record.DispatchNotice(row.Notification, row.delivery.Wakeup), AttemptID: id, Binding: binding, StartedAt: now}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return
}

func progressCheckpointCurrent(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID, checkpoint ports.SHA256, defaultMode bool) (bool, error) {
	// Bind the claimed checkpoint to the current stage and sample. Advancing
	// both the task and its sample must still invalidate a superseded notice.
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT w.metrics_json FROM tasks t
		JOIN watchdog_state w ON w.task_id=t.id AND w.run_id=t.active_run_id AND w.revision=t.revision
		WHERE t.id=? AND w.sample_error IS NULL AND json_extract(t.stage_json,'$.run_id')=w.run_id
		AND json_extract(t.stage_json,'$.stage_id')=json_extract(w.metrics_json,'$.stage')
		AND COALESCE(json_extract(t.stage_json,'$.turn'),0)=COALESCE(json_extract(w.metrics_json,'$.attempt'),0)`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sample, err := record.Decode[notice.ProgressObservation](raw)
	if err != nil {
		return false, err
	}
	_, current, legacy := sample.Milestone(id, run, defaultMode)
	return current != "" && (current == checkpoint || legacy == checkpoint), nil
}

func (s *Local) Finish(ctx context.Context, a ports.NoticeAttempt, r ports.QueueReceipt) (ok bool, err error) {
	if a.Notice.Target == nil || r.Target != *a.Notice.Target || r.AttemptID != a.AttemptID || r.Binding != a.Binding ||
		!queueUUID.MatchString(r.MessageID) || strings.EqualFold(r.MessageID, r.Target) {
		return false, nil
	}
	receipt := strings.ToLower(r.MessageID)
	err = s.write(ctx, func(tx *sql.Tx) error {
		row, e := noticeByID(ctx, tx, a.Notice.ID)
		if e != nil || row == nil {
			return e
		}
		if row.delivery == nil || !sameNotice(record.DispatchNotice(row.Notification, row.delivery.Wakeup), a.Notice) ||
			*row.delivery != (delivery{Attempt: a.AttemptID, Binding: a.Binding, Wakeup: row.delivery.Wakeup}) {
			return nil
		}
		binding, e := s.noticeBinding(*row)
		if e != nil || binding != a.Binding {
			return e
		}
		if row.State == ports.NoticeSent {
			ok = row.ReceiptID != nil && *row.ReceiptID == receipt
			return nil
		}
		if row.State != ports.NoticeUnknown {
			return nil
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state='sent',receipt_id=?,error=NULL,updated_at=? WHERE id=? AND state='unknown'`, receipt, record.Now(), row.ID); e != nil {
			return e
		}
		if _, err := s.event(ctx, tx, row.TaskID, nil, "notification_sent", map[string]any{"notice_id": row.ID, "state": "sent", "queue_receipt": true}); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return ok && err == nil, err
}

func (s *Local) DisposeBeforeSend(ctx context.Context, c ports.NoticeClaim, state ports.NoticeState, reason *ports.ErrorCode) (ok bool, err error) {
	switch state {
	case ports.NoticeMuted, ports.NoticeCancelled, ports.NoticeUnsupported:
	case ports.NoticePending:
		if c.Token == "" {
			return false, record.Error(ports.ErrUsage)
		}
	default:
		return false, record.Error(ports.ErrUsage)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		row, e := noticeByID(ctx, tx, c.Notice.ID)
		if e != nil || row == nil {
			return e
		}
		if c.Token == "" {
			if row.State != ports.NoticePending || !sameNotice(row.Notification, c.Notice) {
				return nil
			}
		} else {
			valid, e := s.validClaim(row, c, time.Now())
			if e != nil || !valid {
				return e
			}
		}
		if e = s.disposeNotice(ctx, tx, row, state, reason); e != nil {
			return e
		}
		ok = true
		return nil
	})
	return ok && err == nil, err
}

func (s *Local) disposeNotice(ctx context.Context, tx *sql.Tx, row *noticeRow, state ports.NoticeState, reason *ports.ErrorCode) error {
	doc := "{}"
	if state == ports.NoticePending && row.delivery != nil && row.delivery.Summary != nil {
		var err error
		doc, err = record.JSON(delivery{Summary: row.delivery.Summary})
		if err != nil {
			return err
		}
	}
	if err := affectedRow(tx, ctx, ports.ErrBusy, `UPDATE notifications SET state=?,error=?,updated_at=?,delivery_json=? WHERE id=? AND state=?`,
		state, reason, record.Now(), doc, row.ID, row.State); err != nil {
		return err
	}
	// A busy thread can remain unattended for days. The pending row records
	// the retry time without appending a task event on every probe.
	if state == ports.NoticePending && reason != nil && *reason == ports.QueueOccupied {
		return nil
	}
	facts := map[string]any{"notice_id": row.ID, "state": state}
	if reason != nil && *reason == ports.CompletionExpired {
		facts["reason"] = *reason
	}
	_, err := s.event(ctx, tx, row.TaskID, nil, "notification_disposed", facts)
	return err
}

// EnqueueNotice returns the retained row so a parent can checkpoint the
// original local notice ID by its business dedupe key.
func (s *Local) EnqueueNotice(ctx context.Context, n ports.Notification) (out ports.Notification, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		if n.Kind == ports.NoticeParent {
			// A controller may have queued the same final product before an
			// upgrade interrupted the notifying checkpoint. Keep that copy.
			prior, err := scanNotice(tx.QueryRowContext(ctx, noticeSelect+" AND n.dedupe_key=?", n.DedupeKey))
			if err == nil && prior.Kind == n.Kind && prior.TaskID == n.TaskID && record.Equal(prior.Target, n.Target) {
				out = prior.Notification
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if e := insertNotice(ctx, tx, n); e != nil {
			return e
		}
		result, e := scanNotice(tx.QueryRowContext(ctx, noticeSelect+" AND n.dedupe_key=?", n.DedupeKey))
		out = result.Notification
		return e
	})
	if err != nil {
		return ports.Notification{}, err
	}
	return
}

func (s *Local) NoticeHistory(ctx context.Context, id ports.TaskID) (out []ports.Notification, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var e error
		out, e = readRows(ctx, tx, func(row scanner) (n ports.Notification, e error) {
			n.TaskID = id
			var created, updated float64
			e = row.Scan(&n.ID, &n.DedupeKey, &n.Kind, &n.Target, &n.Body, &n.State, &n.ReceiptID, &n.Reason, &created, &updated)
			n.CreatedAt, n.UpdatedAt = record.Time(created), record.Time(updated)
			if n.State == ports.NoticeClaimed {
				n.ReceiptID = nil
			}
			return
		}, `SELECT id,dedupe_key,kind,target_session,body,state,receipt_id,error,created_at,updated_at FROM notifications
			WHERE task_id=? ORDER BY created_at,rowid`, id)
		return e
	})
	return
}

func (s *Local) NotificationCounts(ctx context.Context) (counts map[ports.NoticeState]int64, expired int64, err error) {
	counts = map[ports.NoticeState]int64{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT state, COUNT(*),
			SUM(CASE WHEN kind=? AND state='cancelled' AND error=? THEN 1 ELSE 0 END)
			FROM notifications GROUP BY state`, ports.NoticeCompletion, ports.CompletionExpired)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var state ports.NoticeState
			var count, expiredInState int64
			if err := rows.Scan(&state, &count, &expiredInState); err != nil {
				return err
			}
			counts[state] = count
			expired += expiredInState
		}
		return rows.Err()
	})
	return
}
