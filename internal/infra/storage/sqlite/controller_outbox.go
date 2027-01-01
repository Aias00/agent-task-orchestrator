package sqlite

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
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

func (s *Controller) cancelRevokedParentClaims(ctx context.Context, tx controllerTx) error {
	ids, err := readRows(ctx, tx.Tx, func(row scanner) (id ports.TaskID, err error) {
		err = row.Scan(&id)
		return
	}, `SELECT id FROM workflows w WHERE EXISTS (SELECT 1
		FROM json_each(w.state,'$.receipt_outbox.`+record.ParentNoticeField+`') n
		WHERE json_extract(n.value,'$.Notice.State')='claimed') ORDER BY id`)
	if err != nil {
		return err
	}
	now := controllerTime()
	for _, id := range ids {
		p, err := s.parent(ctx, tx, id)
		if err != nil {
			return err
		}
		if p.CancelRevokedClaims(tx.policy, now) {
			if err := saveWorkflowOutbox(ctx, tx, &p.Parent); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Controller) codexOriginAllowed(tx controllerTx, p clusterParent, owner ports.PrincipalID, target *string, kind ports.NoticeKind) (bool, error) {
	if target == nil || *target == "" {
		return false, nil
	}
	if owner != p.Task.Owner || len(p.Definition.NodeRepositories) == 0 {
		return false, nil
	}
	// Original exceptions and normal subscriptions observe the same
	// revocation, including a change between claim and send intent. Legacy
	// workflows can predate the subscription row.
	var revoked bool
	if err := tx.QueryRowContext(tx.ctx, "SELECT EXISTS(SELECT 1 FROM notification_routes WHERE id=? AND revoked)", contract.SubmissionRouteID(p.Task.ID)).Scan(&revoked); err != nil || revoked {
		return false, err
	}
	for site, repo := range p.Definition.NodeRepositories {
		if err := s.requireCommandGrant(tx, owner, ports.CommandKind(ports.OpStatus), site, repo.Alias); err != nil {
			if record.Is(err, ports.ErrForbidden) {
				return false, nil
			}
			return false, err
		}
	}
	_, hidden, err := s.boardProjects(tx.ctx, owner, []ports.TaskID{p.Task.ID})
	if err != nil || hidden[p.Task.ID] {
		return false, err
	}
	if s.embedded == "" {
		return record.PolicyPrincipal(tx.policy, owner).OriginRegistered(target, kind), nil
	}
	if owner == "@local" {
		return true, nil
	}
	g, err := s.embeddedGrant(tx, owner)
	if record.Is(err, ports.ErrForbidden) {
		return false, nil
	}
	return g.Read && (kind != ports.NoticeParentInput || g.Human) && slices.Contains(g.Codex, *target), err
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
			allowed, err = s.codexOriginAllowed(tx, p, n.Owner, n.Notice.Target, n.Notice.Kind)
			if err != nil {
				return err
			}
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
				if grantErr := s.requireWorkflowGrant(tx, p.Task.Owner, node, repo.Alias); grantErr != nil {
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
			if err := s.requireWorkflowGrant(tx, p.Task.Owner, node, p.Task.Repository.Alias); err != nil {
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

func (s *Controller) ParentNoticeHistory(ctx context.Context, id ports.TaskID, c ports.Caller) (rows []map[string]any, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		p, e := s.parent(ctx, tx, id)
		if e != nil {
			return e
		}
		rows, e = p.VisibleNotices(c, func(target *string, kind ports.NoticeKind) (bool, error) {
			return s.codexOriginAllowed(tx, p, c.Principal, target, kind)
		})
		return e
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
		for node, repo := range p.Definition.NodeRepositories {
			if err := s.requireWorkflowGrant(tx, c.Principal, node, repo.Alias); err != nil {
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
	if s.embedded != "" {
		g, err := s.embeddedGrant(tx, c.Principal)
		if record.Is(err, ports.ErrForbidden) {
			return false, nil
		}
		return g.Control && g.Session == c.DSHSession, err
	}
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(value,'$.dsh_session_id')=?1,0)
 FROM json_each(?2,'$.principals') WHERE key=?3`, c.DSHSession, string(tx.policy), c.Principal).Scan(&registered)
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
		if e != nil {
			return e
		}
		delivery, _, kind := p.BlockerDelivery(binding, target, actor)
		// A competing subscription must still see the reservation, including
		// an uncertain attempt. Public status needs current origin access.
		if target == "" && delivery.Destination != "" {
			origin := record.ParentSubmissionOrigin(p.ParentSnapshot)
			ok, err := s.codexOriginAllowed(tx, p, actor, origin.SessionID, kind)
			if err != nil || !ok {
				return err
			}
		}
		out = delivery
		return nil
	})
	return
}
