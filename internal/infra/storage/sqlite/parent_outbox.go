package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Parents) PendingParentNotices(ctx context.Context) (out []ports.Notification, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = readRows(ctx, tx, func(row scanner) (ports.Notification, error) {
			var raw string
			if err := row.Scan(&raw); err != nil {
				return ports.Notification{}, err
			}
			return record.Decode[ports.Notification](raw)
		}, `SELECT json_extract(n.value,'$.Notice') FROM workflows w
			JOIN json_each(w.state_json,'$.receipt_outbox.`+record.ParentNoticeField+`') n
			WHERE w.id LIKE 'task-%' AND json_extract(w.state_json,'$.backend')='local'
				AND COALESCE(json_extract(w.state_json,'$.cluster_mirror'),0)=0
				AND (json_extract(n.value,'$.Notice.State')='pending'
				OR (json_extract(n.value,'$.Notice.State')='claimed' AND julianday(json_extract(n.value,'$.Expires'))<=julianday('now')))
			ORDER BY julianday(json_extract(n.value,'$.Notice.UpdatedAt')), n.key LIMIT 100`)
		return err
	})
	return
}

func (s *Parents) WithParentNotice(ctx context.Context, id ports.TaskID, notice ports.NoticeID, authorize bool, fn func(*record.Parent, bool, time.Time) (bool, error)) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, id)
		if err != nil {
			return err
		}
		if p.Mirror || p.Backend != "local" {
			return record.Error(ports.ErrForbidden)
		}
		n, ok := p.Notifications[notice]
		if !ok {
			return nil
		}
		if n.Attempt == "" && (n.Notice.Kind == ports.NoticeParentFollowUp ||
			n.Notice.Kind == ports.NoticeParentBlocked && p.ResumeLaunchFailures(n.Member, n.RunID) > 0) {
			if err := s.checkLocalFollowThrough(ctx, &p); err != nil {
				return err
			}
		}
		if err := s.checkLocalAnswers(ctx, &p, notice); err != nil {
			return err
		}
		return p.UpdateNotice(true, time.Now(), fn, func() error {
			return saveParentOutbox(ctx, tx, &p)
		})
	})
}

// RecordAnswer commits in the task database while the parent decision fence
// is held. Read that ledger under the same parent-first lock order.
func (s *Parents) checkLocalAnswers(ctx context.Context, p *record.Parent, id ports.NoticeID) error {
	var tasks *database
	defer func() {
		if tasks != nil {
			tasks.Close()
		}
	}()
	return p.CheckNoticeAnswers(id, func(n record.ParentNotification, q ports.RequestID) (bool, error) {
		if tasks == nil {
			db, err := open(ctx, s.taskDB, ports.LocalSchemaVersion, ports.ErrLocalSchemaMismatch, true)
			if err != nil {
				return false, err
			}
			tasks = db
		}
		var answered bool
		err := tasks.read(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM questions q
				JOIN events e ON e.task_id=q.task_id AND json_extract(e.detail_json,'$.request_id')=q.id
				WHERE q.task_id=? AND q.id=? AND q.state='answered' AND e.kind='question_opened'
				AND e.run_id=? AND coalesce(json_extract(e.detail_json,'$.occurrence.generation'),?)=?)`,
				n.MemberID, q, *n.RunID, n.Generation, n.Generation).Scan(&answered)
		})
		return answered, err
	})
}

func (s *Parents) SampleParentProgress(ctx context.Context, id ports.TaskID, interval time.Duration, mode ports.NotificationMode, render record.ParentProgressRenderer, readers ...ports.ParentActivityReader) error {
	return record.SampleParentProgress(ctx, interval, mode, render, readers, func(ctx context.Context, write bool, fn func(*record.Parent, time.Time, time.Time, func(*record.Parent) error) error) error {
		run := s.read
		if write {
			run = s.write
		}
		return run(ctx, func(tx *sql.Tx) error {
			p, err := s.parent(ctx, tx, id)
			if err != nil || p.Mirror || p.Backend != "local" || p.Status != "running" {
				return err
			}
			var seconds float64
			if err := tx.QueryRowContext(ctx, "SELECT created_at FROM workflows WHERE id=?", id).Scan(&seconds); err != nil {
				return err
			}
			return fn(&p, record.Time(seconds), time.Now().UTC(), func(updated *record.Parent) error {
				return saveParentOutbox(ctx, tx, updated)
			})
		})
	})
}

func saveParentOutbox(ctx context.Context, tx *sql.Tx, p *record.Parent) error {
	doc, err := p.EncodeState()
	if err != nil {
		return err
	}
	return affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE workflows SET state_json=? WHERE id=? AND control_epoch=?", doc, p.Task.ID, p.Epoch)
}

func (s *Parents) ParentNoticeHistory(ctx context.Context, id ports.TaskID) (rows []map[string]any, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, id)
		if err == nil && !p.Mirror && p.Backend == "local" {
			rows = p.PublicParentNotices()
		}
		return err
	})
	return
}

func (s *Parents) ReadParentNoticeInbox(ctx context.Context, id ports.TaskID, c ports.Caller) (rows []ports.ParentExceptionNotice, err error) {
	if c.Authority != ports.LocalAuthority || c.Origin != ports.OriginMCP || !c.DSHSession.Valid() {
		return nil, nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, id)
		if err == nil && !p.Mirror && p.Backend == "local" && p.Task.Owner == c.Principal {
			if err := s.checkLocalFollowThrough(ctx, &p); err != nil {
				return err
			}
			if err := s.checkLocalAnswers(ctx, &p, ""); err != nil {
				return err
			}
			rows = p.ReadNoticeInbox(c)
		}
		return err
	})
	return
}
