package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
		if _, ok := p.Notifications[notice]; !ok {
			return nil
		}
		return p.UpdateNotice(true, time.Now(), fn, func() error {
			return saveParentOutbox(ctx, tx, &p)
		})
	})
}

func (s *Parents) SampleParentProgress(ctx context.Context, id ports.TaskID, interval time.Duration, mode ports.NotificationMode, render record.ParentProgressRenderer, readers ...ports.ParentActivityReader) error {
	read := func(tx *sql.Tx) (p record.Parent, created time.Time, err error) {
		p, err = s.parent(ctx, tx, id)
		if err != nil || p.Mirror || p.Backend != "local" || p.Status != "running" {
			return
		}
		var seconds float64
		err = tx.QueryRowContext(ctx, "SELECT created_at FROM workflows WHERE id=?", id).Scan(&seconds)
		return p, record.Time(seconds), err
	}
	var samples []ports.MemberActivity
	if len(readers) > 0 && readers[0] != nil {
		var p record.Parent
		var created time.Time
		if err := s.read(ctx, func(tx *sql.Tx) (err error) {
			p, created, err = read(tx)
			return err
		}); err != nil {
			return err
		}
		if created.IsZero() || !p.ProgressDue(created, time.Now().UTC(), interval, mode) {
			return nil
		}
		samples = readers[0](ctx, p.ParentSnapshot)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		p, created, err := read(tx)
		if err != nil || created.IsZero() {
			return err
		}
		if !p.CaptureProgress(created, time.Now().UTC(), interval, mode, render, samples...) {
			return nil
		}
		return saveParentOutbox(ctx, tx, &p)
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
		if err == nil && !p.Mirror && p.Backend == "local" {
			rows = p.ReadNoticeInbox(c)
		}
		return err
	})
	return
}
