package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Controller) PendingParentNotices(ctx context.Context) (out []ports.Notification, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		out, err = readRows(ctx, tx.Tx, func(row scanner) (ports.Notification, error) {
			var raw string
			if err := row.Scan(&raw); err != nil {
				return ports.Notification{}, err
			}
			return record.Decode[ports.Notification](raw)
		}, `SELECT json_extract(n.value,'$.Notice') FROM workflows w
			JOIN json_each(w.state,'$.receipt_outbox.`+record.ParentNoticeField+`') n
			WHERE w.id LIKE 'task-%' AND json_extract(w.state,'$.backend')='cluster'
				AND COALESCE(json_extract(w.state,'$.cluster_mirror'),0)=0
				AND (json_extract(n.value,'$.Notice.State')='pending'
				OR (json_extract(n.value,'$.Notice.State')='claimed' AND julianday(json_extract(n.value,'$.Expires'))<=julianday('now')))
			ORDER BY julianday(json_extract(n.value,'$.Notice.UpdatedAt')), n.key LIMIT 100`)
		return err
	})
	return
}

func (s *Controller) WithParentNotice(ctx context.Context, id ports.TaskID, notice ports.NoticeID, authorize bool, fn func(*record.Parent, bool, time.Time) (bool, error)) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		p, err := s.parent(ctx, tx, id)
		if err != nil {
			return err
		}
		n, ok := p.Notifications[notice]
		if !ok {
			return nil
		}
		allowed := true
		if authorize {
			for node := range p.Definition.NodeRepositories {
				err := s.requireWorkflowGrant(p.Task.Owner, node, p.Task.Repository.Alias)
				if err == nil && n.Notice.Kind == ports.NoticeProgress {
					err = s.requireWorkflowGrant(p.Task.Owner, node, p.Definition.NodeRepositories[node].Alias)
				}
				if record.Is(err, ports.ErrForbidden) {
					allowed = false
					break
				}
				if err != nil {
					return err
				}
			}
			allowed = allowed && len(p.Definition.NodeRepositories) != 0 && n.Owner == p.Task.Owner
		}

		now := controllerTime()
		if err := checkClusterAnswers(ctx, tx, &p.Parent, notice); err != nil {
			return err
		}
		return p.UpdateNotice(allowed, now, fn, func() error {
			return saveWorkflowOutbox(ctx, tx, &p.Parent)
		})
	})
}

func checkClusterAnswers(ctx context.Context, tx controllerTx, p *record.Parent, id ports.NoticeID) error {
	closed := func(n record.ParentNotification, q ports.RequestID) (bool, *time.Time, error) {
		var answered *float64
		err := tx.QueryRowContext(ctx, `SELECT CASE WHEN json_type(result,'$.data.Detail.answered_at') IN ('real','integer')
			THEN json_extract(result,'$.data.Detail.answered_at') END FROM workflow_commands
			WHERE workflow_id=? AND operation='answer' AND state='acknowledged'
			AND json_extract(arguments,'$.node_id')=? AND json_extract(arguments,'$._generation')=?
			AND json_extract(arguments,'$._run_id')=? AND json_extract(arguments,'$.question_id')=?
			AND COALESCE(json_extract(arguments,'$._control_epoch'),0)=?
			AND json_extract(result,'$.data.Task.ID')=? AND json_extract(result,'$.data.RunID')=?
			AND json_extract(result,'$.data.Detail.request_id')=? ORDER BY seq DESC LIMIT 1`,
			p.Task.ID, n.Member, n.Generation, *n.RunID, q, n.Epoch, n.MemberID, *n.RunID, q).Scan(&answered)
		if err == sql.ErrNoRows {
			return false, nil, nil
		}
		return err == nil, record.StoredTime(answered), err
	}
	if id == "" || p.Notifications[id].Notice.Kind == ports.NoticeParentFollowUp && p.Notifications[id].Attempt == "" {
		if err := p.CheckFollowThroughAnswers(closed); err != nil {
			return err
		}
	}
	return p.CheckNoticeAnswers(id, func(n record.ParentNotification, q ports.RequestID) (bool, error) {
		found, _, err := closed(n, q)
		return found, err
	})
}

func (s *Controller) SampleParentProgress(ctx context.Context, id ports.TaskID, interval time.Duration, mode ports.NotificationMode, render record.ParentProgressRenderer, readers ...ports.ParentActivityReader) error {
	return record.SampleParentProgress(ctx, interval, mode, render, readers, func(ctx context.Context, write bool, fn func(*record.Parent, time.Time, time.Time, func(*record.Parent) error) error) error {
		return s.transaction(ctx, write, func(tx controllerTx) error {
			p, err := s.parent(ctx, tx, id)
			if err != nil || p.Status != "running" || len(p.Definition.NodeRepositories) == 0 {
				return err
			}
			for node, repo := range p.Definition.NodeRepositories {
				if grantErr := s.requireWorkflowGrant(p.Task.Owner, node, repo.Alias); grantErr != nil {
					if record.Is(grantErr, ports.ErrForbidden) {
						return nil
					}
					return grantErr
				}
			}
			now := controllerTime()
			if p.CreatedAt == nil {
				return record.Error(ports.ErrStateCorrupt)
			}
			return fn(&p.Parent, *p.CreatedAt, now.UTC(), func(updated *record.Parent) error {
				return saveWorkflowOutbox(ctx, tx, updated)
			})
		})
	})
}

func (s *Controller) FollowThroughParents(ctx context.Context, cursor *ports.TaskID) (out []ports.TaskID, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		out, err = followThroughParentIDs(ctx, tx.Tx, cursor, "state", "cluster")
		return err
	})
	return
}

func (s *Controller) SampleParentFollowThrough(ctx context.Context, id ports.TaskID, interval time.Duration) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		p, err := s.parent(ctx, tx, id)
		if err != nil || len(p.Definition.NodeRepositories) == 0 {
			return err
		}
		for node := range p.Definition.NodeRepositories {
			if err := s.requireWorkflowGrant(p.Task.Owner, node, p.Task.Repository.Alias); err != nil {
				if record.Is(err, ports.ErrForbidden) {
					return nil
				}
				return err
			}
		}
		if err := checkClusterAnswers(ctx, tx, &p.Parent, ""); err != nil {
			return err
		}
		if p.CaptureFollowThrough(controllerTime(), interval) {
			return saveWorkflowOutbox(ctx, tx, &p.Parent)
		}
		return nil
	})
}

func (s *Controller) ReadParentFollowThrough(ctx context.Context, id ports.TaskID, actor ports.PrincipalID) (out []ports.NoticeFollowThrough, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, id)
		if e != nil || p.Task.Owner != actor || p.Mirror {
			return e
		}
		if e := checkClusterAnswers(ctx, tx, &p.Parent, ""); e != nil {
			return e
		}
		out = p.FollowThroughStatus(controllerTime())
		return nil
	})
	return
}

func saveWorkflowOutbox(ctx context.Context, tx controllerTx, p *record.Parent) error {
	raw, err := p.EncodeState()
	if err != nil {
		return err
	}
	return affectedRow(tx.Tx, ctx, ports.ErrBindingChanged, "UPDATE workflows SET state=?1 WHERE id=?2 AND control_epoch=?3", raw, p.Task.ID, p.Epoch)
}

func (s *Controller) ParentNoticeHistory(ctx context.Context, id ports.TaskID) (rows []map[string]any, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, err := s.parent(ctx, tx, id)
		if err == nil {
			rows = p.PublicParentNotices()
		}
		return err
	})
	return
}

func (s *Controller) ReadParentNoticeInbox(ctx context.Context, id ports.TaskID, c ports.Caller) (rows []ports.ParentExceptionNotice, err error) {
	if c.Authority != ports.ClusterAuthority || c.Origin != ports.OriginMCP || !c.DSHSession.Valid() {
		return nil, nil
	}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, err := s.parent(ctx, tx, id)
		if err != nil || p.Task.Owner != c.Principal || len(p.Definition.NodeRepositories) == 0 {
			return err
		}
		registered, err := s.dshSessionRegistered(ctx, tx, c)
		if err != nil || !registered {
			return err
		}
		for node := range p.Definition.NodeRepositories {
			if err := s.requireWorkflowGrant(c.Principal, node, p.Task.Repository.Alias); err != nil {
				if record.Is(err, ports.ErrForbidden) {
					return nil
				}
				return err
			}
		}
		if err := checkClusterAnswers(ctx, tx, &p.Parent, ""); err != nil {
			return err
		}
		rows = p.ReadNoticeInbox(c)
		return nil
	})
	return
}

func (s *Controller) dshSessionRegistered(ctx context.Context, tx controllerTx, c ports.Caller) (registered bool, err error) {
	if c.Authority != ports.ClusterAuthority || c.Origin != ports.OriginMCP || !c.DSHSession.Valid() {
		return false, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(value,'$.dsh_session_id')=?1,0)
 FROM json_each(?2,'$.principals') WHERE key=?3`, c.DSHSession, string(s.Policy), c.Principal).Scan(&registered)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return
}

func (s *Controller) AcquireParentObserver(ctx context.Context) (func(), error) {
	l, e := lock(ctx, s.Path+".parent-observer.lock", true, false)
	if e != nil {
		return nil, e
	}
	return func() { _ = l.Release() }, nil
}

func (s *Controller) ParentBlockerDelivery(ctx context.Context, root ports.TaskID, binding ports.ExecutionBinding, target string, actor ports.PrincipalID) (out ports.InterventionDelivery, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, root)
		if e == nil {
			out, _ = p.BlockerDelivery(binding, target, actor)
		}
		return e
	})
	return
}
