package postgres

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

func (s *Store) PendingParentNotices(ctx context.Context) (out []ports.Notification, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT n.value->'Notice' FROM ato_cluster.workflows w
			CROSS JOIN LATERAL jsonb_each(w.state->'receipt_outbox'->'`+record.ParentNoticeField+`') n
			WHERE w.id LIKE 'task-%' AND (n.value->'Notice'->>'State'='pending'
				OR (n.value->'Notice'->>'State'='claimed' AND (n.value->>'Expires')::timestamptz<=clock_timestamp()))
			ORDER BY (n.value->'Notice'->>'UpdatedAt')::timestamptz,n.key LIMIT 100`)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowTo[ports.Notification])
		return err
	})
	return
}

func (s *Store) cancelRevokedParentClaims(ctx context.Context, tx pgx.Tx, policy ports.JSONDocument) error {
	rows, err := tx.Query(ctx, `SELECT id FROM ato_cluster.workflows w
		WHERE EXISTS (SELECT 1 FROM jsonb_each(w.state->'receipt_outbox'->'`+record.ParentNoticeField+`') n
		WHERE n.value->'Notice'->>'State'='claimed') ORDER BY id`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[ports.TaskID])
	if err != nil {
		return err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	for _, id := range ids {
		p, err := s.parent(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if p.CancelRevokedClaims(policy, now) {
			if err := saveParentOutbox(ctx, tx, &p.Parent); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) codexOriginAllowed(ctx context.Context, tx pgx.Tx, p clusterParent, owner ports.PrincipalID, target *string, kind ports.NoticeKind, sending bool) (bool, error) {
	if owner != p.Task.Owner || len(p.Definition.NodeRepositories) == 0 {
		return false, nil
	}
	policy, err := currentPrincipal(ctx, tx, owner)
	if err != nil || !policy.OriginRegistered(target, kind) {
		return false, err
	}
	// Serialize the send intent with explicit route revocation. Older
	// workflow outboxes may have no corresponding subscription row.
	query := "SELECT revoked FROM ato_cluster.notification_routes WHERE id=$1"
	if sending {
		query += " FOR SHARE"
	}
	var revoked bool
	err = tx.QueryRow(ctx, query, contract.SubmissionRouteID(p.Task.ID)).Scan(&revoked)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if revoked {
		return false, nil
	}
	for site, repo := range p.Definition.NodeRepositories {
		if err := requireParentGrant(ctx, tx, owner, site, repo.Alias); err != nil {
			if record.Is(err, ports.ErrForbidden) {
				return false, nil
			}
			return false, err
		}
	}
	projects, err := s.boardProjects(ctx, tx, []ports.TaskID{p.Task.ID}, owner)
	project, linked := projects[p.Task.ID]
	return !linked || project != "", err
}

func (s *Store) WithParentNotice(ctx context.Context, id ports.TaskID, notice ports.NoticeID, authorize bool, fn func(*record.Parent, bool, time.Time) (bool, error)) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, err := s.parent(ctx, tx, id, true)
		if err != nil {
			return err
		}
		n, ok := p.Notifications[notice]
		if !ok {
			return nil
		}
		allowed := true
		if authorize {
			allowed, err = s.codexOriginAllowed(ctx, tx, p, n.Owner, n.Notice.Target, n.Notice.Kind, true)
			if err != nil {
				return err
			}
		}

		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		if err := checkClusterAnswers(ctx, tx, &p.Parent, notice); err != nil {
			return err
		}
		return p.UpdateNotice(allowed, now, fn, func() error {
			return saveParentOutbox(ctx, tx, &p.Parent)
		})
	})
}

func checkClusterAnswers(ctx context.Context, tx pgx.Tx, p *record.Parent, id ports.NoticeID) error {
	closed := func(n record.ParentNotification, q ports.RequestID) (bool, *time.Time, error) {
		var answered *float64
		err := tx.QueryRow(ctx, `SELECT CASE WHEN jsonb_typeof(result#>'{data,Detail,answered_at}')='number'
			THEN (result#>>'{data,Detail,answered_at}')::double precision END FROM ato_cluster.workflow_commands
			WHERE workflow_id=$1 AND operation='answer' AND state='acknowledged'
			AND arguments->>'node_id'=$2 AND arguments->>'_generation'=$3
			AND arguments->>'_run_id'=$4 AND arguments->>'question_id'=$5
			AND COALESCE(arguments->>'_control_epoch','0')=$7
			AND result#>>'{data,Task,ID}'=$6 AND result#>>'{data,RunID}'=$4
			AND result#>>'{data,Detail,request_id}'=$5 ORDER BY seq DESC LIMIT 1`,
			p.Task.ID, n.Member, strconv.FormatInt(int64(n.Generation), 10), *n.RunID, q, n.MemberID, strconv.FormatInt(int64(n.Epoch), 10)).Scan(&answered)
		if errors.Is(err, pgx.ErrNoRows) {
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

func (s *Store) SampleParentProgress(ctx context.Context, id ports.TaskID, interval time.Duration, mode ports.NotificationMode, render record.ParentProgressRenderer, readers ...ports.ParentActivityReader) error {
	return record.SampleParentProgress(ctx, interval, mode, render, readers, func(ctx context.Context, write bool, fn func(*record.Parent, time.Time, time.Time, func(*record.Parent) error) error) error {
		return s.tx(ctx, !write, true, func(tx pgx.Tx) error {
			p, err := s.parent(ctx, tx, id, write)
			if err != nil || p.Status != "running" || len(p.Definition.NodeRepositories) == 0 {
				return err
			}
			for node, repo := range p.Definition.NodeRepositories {
				if grantErr := requireParentGrant(ctx, tx, p.Task.Owner, node, repo.Alias); grantErr != nil {
					if record.Is(grantErr, ports.ErrForbidden) {
						return nil
					}
					return grantErr
				}
			}
			var seconds float64
			var now time.Time
			if err := tx.QueryRow(ctx, "SELECT created_at,clock_timestamp() FROM ato_cluster.workflows WHERE id=$1", id).Scan(&seconds, &now); err != nil {
				return err
			}
			return fn(&p.Parent, record.Time(seconds), now.UTC(), func(updated *record.Parent) error {
				return saveParentOutbox(ctx, tx, updated)
			})
		})
	})
}

func (s *Store) FollowThroughParents(ctx context.Context, cursor *ports.TaskID) (out []ports.TaskID, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `SELECT id FROM ato_cluster.workflows WHERE id LIKE 'task-%'
			AND ($1::text IS NULL OR id>$1) AND NOT stop_requested
			AND state->>'status' NOT IN ('completed','stopped','notifying') AND state->>'backend'='cluster'
			AND state->'origin'->>0 IN ('codex','dsh') AND state->'origin'->>1 IS NOT NULL ORDER BY id LIMIT 100`, cursor)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, pgx.RowTo[ports.TaskID])
		return e
	})
	return
}

func (s *Store) SampleParentFollowThrough(ctx context.Context, id ports.TaskID, interval time.Duration) error {
	return s.tx(ctx, false, true, func(tx pgx.Tx) error {
		p, err := s.parent(ctx, tx, id, true)
		if err != nil || len(p.Definition.NodeRepositories) == 0 {
			return err
		}
		for node := range p.Definition.NodeRepositories {
			if err := requireParentGrant(ctx, tx, p.Task.Owner, node, p.Task.Repository.Alias); err != nil {
				if record.Is(err, ports.ErrForbidden) {
					return nil
				}
				return err
			}
		}
		if err := checkClusterAnswers(ctx, tx, &p.Parent, ""); err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		if p.CaptureFollowThrough(now.UTC(), interval) {
			return saveParentOutbox(ctx, tx, &p.Parent)
		}
		return nil
	})
}

func (s *Store) ReadParentFollowThrough(ctx context.Context, id ports.TaskID, actor ports.PrincipalID) (out []ports.NoticeFollowThrough, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, id, false)
		if e != nil || p.Task.Owner != actor || p.Mirror {
			return e
		}
		if e := checkClusterAnswers(ctx, tx, &p.Parent, ""); e != nil {
			return e
		}
		var now time.Time
		if e := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); e != nil {
			return e
		}
		out = p.FollowThroughStatus(now.UTC())
		return nil
	})
	return
}

func saveParentOutbox(ctx context.Context, tx pgx.Tx, p *record.Parent) error {
	raw, err := p.EncodeState()
	if err != nil {
		return err
	}
	return changed(ctx, tx, ports.ErrBindingChanged, "UPDATE ato_cluster.workflows SET state=$1::jsonb WHERE id=$2 AND control_epoch=$3", raw, p.Task.ID, p.Epoch)
}

func (s *Store) ParentNoticeHistory(ctx context.Context, id ports.TaskID, c ports.Caller) (rows []map[string]any, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, id, false)
		if e != nil {
			return e
		}
		rows, e = p.VisibleNotices(c, func(target *string, kind ports.NoticeKind) (bool, error) {
			return s.codexOriginAllowed(ctx, tx, p, c.Principal, target, kind, false)
		})
		return e
	})
	return
}

func (s *Store) ReadParentNoticeInbox(ctx context.Context, id ports.TaskID, c ports.Caller) (rows []ports.ParentExceptionNotice, err error) {
	if c.Authority != ports.ClusterAuthority || c.Origin != ports.OriginMCP || !c.DSHSession.Valid() {
		return nil, nil
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, err := s.parent(ctx, tx, id, false)
		if err != nil || p.Task.Owner != c.Principal || len(p.Definition.NodeRepositories) == 0 {
			return err
		}
		registered, err := s.dshSessionRegistered(ctx, tx, c)
		if err != nil || !registered {
			return err
		}
		for node, repo := range p.Definition.NodeRepositories {
			if err := requireParentGrant(ctx, tx, c.Principal, node, repo.Alias); err != nil {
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

func (s *Store) dshSessionRegistered(ctx context.Context, tx pgx.Tx, c ports.Caller) (registered bool, err error) {
	if c.Authority != ports.ClusterAuthority || c.Origin != ports.OriginMCP || !c.DSHSession.Valid() {
		return false, nil
	}
	err = tx.QueryRow(ctx, `SELECT COALESCE(policy_sha256=$3 AND
		policy->'principals'->$1::text->>'dsh_session_id'=$2, false)
		FROM ato_cluster.meta WHERE singleton`, c.Principal, c.DSHSession, s.currentPolicySHA()).Scan(&registered)
	return
}

// AcquireParentObserver pins the controller queue owner for this authority.
// Closing the dedicated connection releases the session lock on normal exit
// or process failure. Individual deliveries still use the durable row CAS.
func (s *Store) AcquireParentObserver(ctx context.Context) (func(), error) {
	if s.Pool == nil {
		return nil, record.Error(ports.ErrUnsupportedCapability)
	}
	conn, err := pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, mapError(err)
	}
	closeConn := func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(stop)
	}
	var owned bool
	err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", projectsql.PostgresParentObserverLock).Scan(&owned)
	if err != nil || !owned {
		closeConn()
		if err != nil {
			return nil, mapError(err)
		}
		return nil, record.Error(ports.ErrBusy)
	}
	return closeConn, nil
}

func (s *Store) ParentBlockerDelivery(ctx context.Context, root ports.TaskID, binding ports.ExecutionBinding, target string, actor ports.PrincipalID) (out ports.InterventionDelivery, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		p, e := s.parent(ctx, tx, root, false)
		if e != nil {
			return e
		}
		delivery, _, kind := p.BlockerDelivery(binding, target, actor)
		if target == "" && delivery.Destination != "" {
			origin := record.ParentSubmissionOrigin(p.ParentSnapshot)
			ok, err := s.codexOriginAllowed(ctx, tx, p, actor, origin.SessionID, kind, false)
			if err != nil || !ok {
				return err
			}
		}
		out = delivery
		return nil
	})
	return
}
