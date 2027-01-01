package record

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

//go:embed board_notifications.sql
var BoardNotificationDDL string

type NotificationRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

type NotificationQuery struct {
	Exec func(string, ...any) (int64, error)
	Row  func(string, ...any) interface{ Scan(...any) error }
	Rows func(string, []any, func(NotificationRows) error) error
}

type NotificationLedger struct {
	// The desktop task policy is part of the same transaction as first
	// materialization and the transition to a durable send intent.
	FailureMuted func(NotificationQuery, ports.BoardNotice) (bool, error)
	Run          func(context.Context, bool, func(NotificationQuery) error) error
}

var _ ports.BoardNotificationStore = NotificationLedger{}

// PostgreSQL keeps the same ledger statements in its cluster schema.
func PostgresNotificationSQL(query string) string {
	query = strings.ReplaceAll(query, "notification_routes", "ato_cluster.notification_routes")
	query = strings.ReplaceAll(query, "notification_outbox", "ato_cluster.notification_outbox")
	query = strings.ReplaceAll(query, "lifecycle_ingress", "ato_cluster.lifecycle_ingress")
	var out strings.Builder
	for i, part := range strings.Split(query, "?") {
		if i > 0 {
			fmt.Fprintf(&out, "$%d", i)
		}
		out.WriteString(part)
	}
	return out.String()
}

const routeColumns = "id,owner,root_id,task_id,channel,target,events,revoked"
const maxNotificationPageSize = 100

// BindSubmissionRoute runs in the admission transaction, before publishing
// the command. The private thread reference stays in the delivery ledger.
func BindSubmissionRoute(a ports.ClusterAdmission, exec func(string, ...any) error) error {
	if a.Kind != ports.CommandSubmit || a.SubmissionTarget == nil {
		return nil
	}
	if a.Request.Caller.Origin != ports.OriginCLI || a.BusinessOrigin != "codex" || a.Request.Caller.Principal == "" || a.Task.ID == "" {
		return Error(ports.ErrBindingChanged)
	}
	return bindOriginRoute(a.Task.ID, a.Task.ID, a.Request.Caller.Principal, *a.SubmissionTarget, exec)
}

// The workflow outbox already owns member exceptions at the original
// destination. The root subscription also observes the final settlement
// and terminal state, which never produce an exception outbox row.
func BindParentRoute(p Parent, exec func(string, ...any) error) error {
	origin := p.noticeOrigin()
	if origin.Kind != "codex" || origin.SessionID == nil {
		return nil
	}
	return bindOriginRoute(p.Task.ID, p.Task.ID, p.Task.Owner, *origin.SessionID, exec)
}

func bindOriginRoute(root, id ports.TaskID, owner ports.PrincipalID, target string, exec func(string, ...any) error) error {
	events, err := JSON([]ports.BoardNoticeKind{ports.BoardNoticeQuestion, ports.BoardNoticeAcceptance,
		ports.BoardNoticeBlocked, ports.BoardNoticeFailed, ports.BoardNoticeStalled, ports.BoardNoticeCompleted, ports.BoardNoticeStopped})
	if err != nil {
		return err
	}
	return exec("INSERT INTO notification_routes("+routeColumns+") VALUES(?,?,?,?,?,?,?,false)",
		contract.SubmissionRouteID(id), owner, root, id, ports.ChannelCodex,
		strings.ToLower(target), events)
}

func scanNotificationRoute(row interface{ Scan(...any) error }) (out ports.NotificationRoute, err error) {
	var events string
	err = row.Scan(&out.ID, &out.Owner, &out.Root, &out.Task, &out.Channel, &out.Target, &events, &out.Revoked)
	if err == nil && json.Unmarshal([]byte(events), &out.Events) != nil {
		err = Error(ports.ErrStateCorrupt)
	}
	return out, err
}

func (s NotificationLedger) PutNotificationRoute(ctx context.Context, route ports.NotificationRoute) (out ports.NotificationRoute, err error) {
	events, err := JSON(route.Events)
	if err != nil {
		return out, err
	}
	err = s.Run(ctx, true, func(q NotificationQuery) error {
		_, err := q.Exec(`INSERT INTO notification_routes(`+routeColumns+`)
			VALUES(?,?,?,?,?,?,?,false) ON CONFLICT DO NOTHING`,
			route.ID, route.Owner, route.Root, route.Task, route.Channel, route.Target, events)
		if err != nil {
			return err
		}
		row := q.Row("SELECT "+routeColumns+" FROM notification_routes WHERE id=? OR (owner=? AND task_id=? AND channel=? AND target=? AND revoked=false) ORDER BY CASE WHEN id=? THEN 0 ELSE 1 END LIMIT 1",
			route.ID, route.Owner, route.Task, route.Channel, route.Target, route.ID)
		existing, err := scanNotificationRoute(row)
		if err != nil {
			return err
		}
		if existing.Owner != route.Owner {
			return Error(ports.ErrForbidden)
		}
		if existing.Revoked {
			return Error(ports.ErrRequestConflict)
		}
		out = existing
		return nil
	})
	return
}

func (s NotificationLedger) NotificationRoute(ctx context.Context, id string) (out ports.NotificationRoute, err error) {
	err = s.Run(ctx, false, func(q NotificationQuery) error {
		out, err = scanNotificationRoute(q.Row("SELECT "+routeColumns+" FROM notification_routes WHERE id=?", id))
		return err
	})
	return
}

func (s NotificationLedger) NotificationRoutes(ctx context.Context, owner ports.PrincipalID, channel ports.NotificationChannel, after string, limit int) (out []ports.NotificationRoute, err error) {
	if limit <= 0 {
		return nil, Error(ports.ErrUsage)
	}
	out = []ports.NotificationRoute{}
	err = s.Run(ctx, false, func(q NotificationQuery) error {
		return q.Rows("SELECT "+routeColumns+` FROM notification_routes
			WHERE owner=? AND channel=? AND id>? AND revoked=false ORDER BY id LIMIT ?`, []any{owner, channel, after, min(limit, maxNotificationPageSize)}, func(rows NotificationRows) error {
			for rows.Next() {
				route, err := scanNotificationRoute(rows)
				if err != nil {
					return err
				}
				out = append(out, route)
			}
			return rows.Err()
		})
	})
	return
}

func (s NotificationLedger) TaskNotificationRoutes(ctx context.Context, owner ports.PrincipalID, task ports.TaskID, after string, limit int) (out []ports.NotificationRoute, err error) {
	err = s.Run(ctx, false, func(q NotificationQuery) error {
		return q.Rows("SELECT "+routeColumns+` FROM notification_routes
			WHERE owner=? AND task_id=? AND id>? AND revoked=false ORDER BY id LIMIT ?`, []any{owner, task, after, limit}, func(rows NotificationRows) error {
			for rows.Next() {
				route, err := scanNotificationRoute(rows)
				if err != nil {
					return err
				}
				out = append(out, route)
			}
			return rows.Err()
		})
	})
	return out, err
}

// NotificationRoutesActive checks an entire page selection in one SQL snapshot.
func (s NotificationLedger) NotificationRoutesActive(ctx context.Context, owner ports.PrincipalID, channel ports.NotificationChannel, ids []string) (bool, error) {
	if len(ids) == 0 || len(ids) > maxNotificationPageSize {
		return false, Error(ports.ErrUsage)
	}
	args := make([]any, 0, len(ids)+2)
	args = append(args, owner, channel)
	for _, id := range ids {
		args = append(args, id)
	}
	var count int
	err := s.Run(ctx, false, func(q NotificationQuery) error {
		return q.Row(`SELECT count(*) FROM notification_routes
			WHERE owner=? AND channel=? AND revoked=false AND id IN (?`+
			strings.Repeat(",?", len(ids)-1)+")", args...).Scan(&count)
	})
	return err == nil && count == len(ids), err
}

func (s NotificationLedger) RevokeNotificationRoute(ctx context.Context, owner ports.PrincipalID, id string) (ok bool, err error) {
	err = s.Run(ctx, true, func(q NotificationQuery) error {
		changed, err := q.Exec("UPDATE notification_routes SET revoked=true WHERE id=? AND owner=?", id, owner)
		if err != nil || changed == 0 {
			return err
		}
		ok = true
		_, err = q.Exec("UPDATE notification_outbox SET state='cancelled' WHERE route_id=? AND state='pending'", id)
		return err
	})
	return
}

const noticeColumns = "id,route_id,event,state,attempt,receipt"

func scanBoardNotice(row interface{ Scan(...any) error }) (out ports.BoardNotice, err error) {
	var id, routeID, event string
	var attempt, receipt string
	var state ports.BoardNoticeState
	err = row.Scan(&id, &routeID, &event, &state, &attempt, &receipt)
	if err == nil {
		if json.Unmarshal([]byte(event), &out) != nil {
			return out, Error(ports.ErrStateCorrupt)
		}
		out.ID, out.RouteID, out.State, out.Attempt, out.Receipt = id, routeID, state, attempt, receipt
	}
	return
}

func (s NotificationLedger) suppressFailure(q NotificationQuery, n ports.BoardNotice) (bool, error) {
	if s.FailureMuted == nil || n.RouteID != contract.SubmissionRouteID(n.TaskID) || n.Kind != ports.BoardNoticeFailed && n.Kind != ports.BoardNoticeBlocked {
		return false, nil
	}
	muted, err := s.FailureMuted(q, n)
	if err != nil || !muted {
		return false, err
	}
	// Only pending rows can move. A committed intent may already have
	// crossed the channel boundary and must retain its original attempt.
	n.DeliveryIssue = ports.TaskFailureMuted
	n.State = ports.BoardNoticeCancelled
	n.UpdatedAt = new(time.Now().UTC())
	doc, err := JSON(n)
	if err != nil {
		return false, err
	}
	_, err = q.Exec("UPDATE notification_outbox SET state='cancelled',event=? WHERE id=? AND route_id=? AND state='pending'", doc, n.ID, n.RouteID)
	return true, err
}

func (s NotificationLedger) PutBoardNotice(ctx context.Context, event ports.BoardNotice) (out ports.BoardNotice, err error) {
	now := Time(Now())
	event.UpdatedAt = &now
	doc, err := JSON(event)
	if err != nil {
		return out, err
	}
	err = s.Run(ctx, true, func(q NotificationQuery) error {
		// Serialize enrollment and send intent with route revocation in both stores.
		if n, err := q.Exec("UPDATE notification_routes SET revoked=false WHERE id=? AND revoked=false", event.RouteID); err != nil || n == 0 {
			if err != nil {
				return err
			}
			return Error(ports.ErrNotFound)
		}
		_, err := q.Exec(`INSERT INTO notification_outbox(`+noticeColumns+`)
			VALUES(?,?,?,'pending','','') ON CONFLICT(id) DO NOTHING`, event.ID, event.RouteID, doc)
		if err != nil {
			return err
		}
		if _, err = s.suppressFailure(q, event); err != nil {
			return err
		}
		out, err = scanBoardNotice(q.Row("SELECT "+noticeColumns+" FROM notification_outbox WHERE route_id=? AND id=?", event.RouteID, event.ID))
		return err
	})
	return
}

func (s NotificationLedger) BoardNotice(ctx context.Context, route, id string) (out ports.BoardNotice, err error) {
	err = s.Run(ctx, false, func(q NotificationQuery) error {
		out, err = scanBoardNotice(q.Row("SELECT "+noticeColumns+" FROM notification_outbox WHERE route_id=? AND id=?", route, id))
		return err
	})
	return
}

func (s NotificationLedger) BoardNoticeReceipts(ctx context.Context, route string, state ports.BoardNoticeState, after string, limit int) (out []ports.BoardNotice, err error) {
	if limit <= 0 {
		return nil, Error(ports.ErrUsage)
	}
	out = []ports.BoardNotice{}
	err = s.Run(ctx, false, func(q NotificationQuery) error {
		return q.Rows("SELECT "+noticeColumns+` FROM notification_outbox
			WHERE route_id=? AND state=? AND id>? ORDER BY id LIMIT ?`, []any{route, state, after, min(limit, maxNotificationPageSize)}, func(rows NotificationRows) error {
			for rows.Next() {
				entry, err := scanBoardNotice(rows)
				if err != nil {
					return err
				}
				out = append(out, entry)
			}
			return rows.Err()
		})
	})
	return
}

func (s NotificationLedger) AdvanceBoardNotice(ctx context.Context, old, next ports.BoardNotice) (ok bool, err error) {
	doc, err := JSON(next)
	if err != nil {
		return false, err
	}
	err = s.Run(ctx, true, func(q NotificationQuery) error {
		expire := old.State == ports.BoardNoticePending && next.State == ports.BoardNoticeCancelled && next.DeliveryIssue == ports.CompletionExpired
		if expire || next.State == ports.BoardNoticeUncertain || next.State == ports.BoardNoticePending && next.DeliveryIssue != old.DeliveryIssue {
			n, err := q.Exec("UPDATE notification_routes SET revoked=false WHERE id=? AND revoked=false", old.RouteID)
			if err != nil || n == 0 {
				return err
			}
			// An expired completion cannot become an ordinary send after
			// settings change or a destination check races a queue sweep.
			current, err := scanBoardNotice(q.Row("SELECT "+noticeColumns+" FROM notification_outbox WHERE route_id=? AND id=?", old.RouteID, old.ID))
			if err != nil || current.DeliveryIssue != old.DeliveryIssue {
				return err
			}
		}
		if next.State == ports.BoardNoticeUncertain {
			if suppressed, err := s.suppressFailure(q, old); suppressed || err != nil {
				return err
			}
			if next.Incident != "" {
				route, err := scanNotificationRoute(q.Row("SELECT "+routeColumns+" FROM notification_routes WHERE id=?", old.RouteID))
				if err != nil {
					return err
				}
				// This internal row shares the outbox primary key so two
				// authorities processing separate subscriptions cannot both
				// claim the same incident for this destination. It commits
				// with the uncertain attempt and is never a delivery receipt.
				n, err := q.Exec(`INSERT INTO notification_outbox(`+noticeColumns+`)
					VALUES(?,?,?,'cancelled','','') ON CONFLICT(id) DO NOTHING`,
					boardIncidentKey(route, next.Incident), old.RouteID, old.ID)
				if err != nil {
					return err
				}
				if n == 0 {
					return Error(ports.ErrRequestConflict)
				}
			}
		}
		changed, err := q.Exec(`UPDATE notification_outbox SET state=?,attempt=?,receipt=?,event=?
			WHERE id=? AND route_id=? AND state=? AND attempt=? AND receipt=?`,
			next.State, next.Attempt, next.Receipt, doc, old.ID, old.RouteID, old.State, old.Attempt, old.Receipt)
		ok = changed == 1
		if err == nil && ok && expire {
			// Keep disposition and summary work in the same commit. A restart
			// before queue acquisition finds the exact same unsent summary.
			queued := next
			queued.ID, queued.SummaryOf, queued.State = contract.ExpirySummaryID(old.ID), old.ID, ports.BoardNoticePending
			raw, err := JSON(queued)
			if err != nil {
				return err
			}
			_, err = q.Exec("INSERT INTO notification_outbox("+noticeColumns+") VALUES(?,?,?,'pending','','')", queued.ID, queued.RouteID, raw)
			return err
		}
		if err == nil && !ok && next.State == ports.BoardNoticeUncertain && next.Incident != "" {
			return Error(ports.ErrRequestConflict)
		}
		return err
	})
	if ports.Is(err, ports.ErrRequestConflict) {
		return false, nil
	}
	return
}

func boardIncidentKey(route ports.NotificationRoute, incident ports.SHA256) string {
	target := route.Target
	if route.Channel == ports.ChannelCodex {
		target = strings.ToLower(target)
	}
	key, _ := json.Marshal([]string{string(route.Channel), target, string(incident)})
	return "incident-" + string(Digest(key))
}

func (s NotificationLedger) BoardIncidentClaimed(ctx context.Context, route ports.NotificationRoute, event ports.BoardNotice) (claimed bool, err error) {
	err = s.Run(ctx, false, func(q NotificationQuery) error {
		if event.PriorDeliveryIncident != "" && event.Kind == ports.BoardNoticeCompleted {
			// The old marker points at the actual send intent, even on another
			// subscription. Only a proven manual prompt is a distinct effect.
			var owner *string
			err := q.Row(`SELECT (SELECT coalesce(n.event,'') FROM notification_outbox i
				LEFT JOIN notification_outbox n ON n.id=i.event AND n.route_id=i.route_id
				WHERE i.id=? AND i.event<>?)`, boardIncidentKey(route, event.PriorDeliveryIncident), event.ID).Scan(&owner)
			if err != nil {
				return err
			}
			if owner != nil {
				var prior ports.BoardNotice
				if json.Unmarshal([]byte(*owner), &prior) != nil || prior.Kind != ports.BoardNoticeAcceptance ||
					(prior.State != ports.BoardNoticeUncertain && prior.State != ports.BoardNoticeSent) ||
					prior.Incident != event.PriorDeliveryIncident || prior.TaskID != event.TaskID || !Equal(prior.RunID, event.RunID) ||
					prior.ProductID != event.ProductID || prior.Outcome == nil || event.Outcome == nil ||
					prior.Outcome.Update != event.Outcome.Update || prior.Outcome.Manual != ports.NoticeStepPending {
					claimed = true
					return nil
				}
			}
		}
		return q.Row("SELECT EXISTS(SELECT 1 FROM notification_outbox WHERE id=? AND event<>?)",
			boardIncidentKey(route, event.Incident), event.ID).Scan(&claimed)
	})
	return
}
