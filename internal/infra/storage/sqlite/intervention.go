package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) Intervention(ctx context.Context, expected ports.TaskRecord, run *ports.RunID) (out *ports.InterventionNotice, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		row, err := s.task(ctx, tx, expected.Summary.Task.ID)
		if err != nil || row.Revision != expected.Revision || !record.Equal(row.active, run) {
			return err
		}
		out, err = readIntervention(ctx, tx, row, expected.Summary.Task.Generation, time.Now())
		return err
	})
	return
}

func readIntervention(ctx context.Context, tx *sql.Tx, row taskRow, generation *ports.Generation, now time.Time) (*ports.InterventionNotice, error) {
	notice, _, err := readInterventionReceipt(ctx, tx, row, generation, now)
	return notice, err
}

func readInterventionReceipt(ctx context.Context, tx *sql.Tx, row taskRow, generation *ports.Generation, now time.Time) (*ports.InterventionNotice, ports.NoticeID, error) {
	if row.Stop || (row.Summary.State != "blocked" && row.Summary.State != "running" && row.Summary.State != "failed") {
		return nil, "", nil
	}
	id := row.Summary.Task.ID
	out := &ports.InterventionNotice{ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: row.active, Generation: generation}}
	var key, alert string
	var since float64
	var baseline bool
	if row.Summary.State == "running" {
		// A current sample must still support the same alert. Read time is
		// bounded independently of how long the alert has been retained.
		var sampled, interval float64
		err := tx.QueryRowContext(ctx, `SELECT a.id,a.first_seen,w.sampled_at,json_extract(w.metrics_json,'$.interval_seconds')
			FROM watchdog_alerts a JOIN watchdog_state w ON w.task_id=a.task_id
			WHERE a.task_id=? AND a.code=? AND a.state='active' AND a.run_id=w.run_id AND w.run_id=?
			AND a.last_seen=w.sampled_at AND w.revision=? AND w.sample_error IS NULL AND w.diff_error IS NULL
			AND json_extract(w.metrics_json,'$.stall_ready')=1 AND w.sampled_at<=?
			AND w.sampled_at>=?-2*json_extract(w.metrics_json,'$.interval_seconds')
			AND json_extract(w.metrics_json,'$.generation') IS ? ORDER BY a.last_seen DESC LIMIT 1`,
			id, ports.WatchdogStalled, row.active, row.Revision, record.Unix(now), record.Unix(now), generation).
			Scan(&alert, &since, &sampled, &interval)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		out.Event, out.Occurrence, out.Reason = ports.BoardNoticeStalled, alert, ports.WatchdogStalled
		out.ObservedAt, out.ExpiresAt = new(record.Time(sampled)), new(record.Time(sampled+2*interval))
	} else {
		out.Event = ports.BoardNoticeBlocked
		if row.Summary.State == "failed" {
			out.Event = ports.BoardNoticeFailed
		}
		if row.Summary.Blocker != nil {
			out.Reason = *row.Summary.Blocker
		}
		since = record.Unix(row.Summary.Updated)
		if row.active != nil {
			// A retained run settlement identifies the failure even if a later
			// unrelated write changed the task's general update timestamp.
			var settled float64
			err := tx.QueryRowContext(ctx, `SELECT settled_at FROM runs WHERE id=? AND task_id=? AND outcome=? AND error_code IS ? AND settled_at IS NOT NULL`,
				row.active, id, row.Summary.State, row.Summary.Blocker).Scan(&settled)
			if err == nil {
				since = settled
				key = fmt.Sprintf("failure:%s:%s", id, *row.active)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, "", err
			}
		}
		err := tx.QueryRowContext(ctx, `SELECT a.id,COALESCE(json_extract(a.evidence_json,'$.baseline_only'),0)
			FROM watchdog_alerts a WHERE a.task_id=? AND a.run_id IS ? AND a.code=?
			AND a.state='active' AND a.first_seen>=? AND COALESCE(json_extract(a.evidence_json,'$.reason'),'')=?
			ORDER BY a.first_seen DESC LIMIT 1`, id, row.active, ports.WatchdogUnhandledFailure, since, out.Reason).Scan(&alert, &baseline)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, "", err
		}
		out.Occurrence = alert
	}
	delivery := ports.InterventionDelivery{Destination: "workbench", State: ports.NoticeUnsupported, Reason: "NO_ORIGIN_DESTINATION"}
	if row.Origin.Kind == "codex" && row.Origin.SessionID == nil {
		delivery.Reason = "ORIGIN_SESSION_UNVERIFIED"
	}
	var target *string
	if row.Origin.Kind == "codex" && row.Origin.SessionID != nil && queueUUID.MatchString(*row.Origin.SessionID) {
		target = row.Origin.SessionID
		delivery.Destination, delivery.State, delivery.Reason = "origin_codex", ports.NoticeUnqueued, "AWAITING_OBSERVER"
		if baseline {
			delivery.Reason = "NOTICE_NOT_QUEUED"
		}
	}
	var updated float64
	var reason *ports.ErrorCode
	var noticeID ports.NoticeID
	// Older failure keys used the fingerprint. Require same-run event
	// evidence and the current settlement boundary before taking one.
	err := tx.QueryRowContext(ctx, `SELECT n.id,CASE WHEN n.state='sent' AND COALESCE(n.receipt_id,'')='' THEN 'unknown' ELSE n.state END,n.error,n.updated_at
			FROM notifications n WHERE n.task_id=? AND n.target_session IS ? AND n.created_at>=?
			AND (? IS NOT NULL OR n.state='unsupported')
			AND ((n.kind='failure' AND ?<>'' AND (n.dedupe_key=? OR n.dedupe_key=(
				SELECT 'failure:'||e.task_id||':'||json_extract(e.detail_json,'$.fingerprint')
				FROM events e WHERE e.task_id=n.task_id AND e.run_id=? AND e.kind IN ('worker_failure_evidence','runtime_incident')
				AND length(json_extract(e.detail_json,'$.fingerprint'))=64 ORDER BY e.id DESC LIMIT 1)))
			OR (n.kind='watchdog' AND ?<>'' AND n.dedupe_key='watchdog:'||?))
			ORDER BY CASE n.state WHEN 'sent' THEN 0 WHEN 'unknown' THEN 1 WHEN 'claimed' THEN 2
				WHEN 'pending' THEN 2 WHEN 'muted' THEN 4 WHEN 'unsupported' THEN 5 ELSE 6 END,
				CASE n.kind WHEN 'failure' THEN 0 ELSE 1 END,n.created_at DESC LIMIT 1`,
		id, target, since, target, key, key, row.active, alert, alert).Scan(&noticeID, &delivery.State, &reason, &updated)
	if err == nil {
		delivery.At = new(record.Time(updated))
		if target != nil {
			delivery.Reason = interventionError(delivery.State, reason)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}
	out.Deliveries = []ports.InterventionDelivery{delivery}
	return out, noticeID, nil
}

// Competing rows can be retained from older runtimes. The transaction that
// records native send intent arbitrates those rows for the same destination.
func (s *Local) competingIntervention(ctx context.Context, tx *sql.Tx, row *noticeRow) (*ports.NoticeState, error) {
	task, err := s.task(ctx, tx, row.TaskID)
	if err != nil || task.Summary.State != "blocked" && task.Summary.State != "failed" {
		return nil, err
	}
	selected, id, err := readInterventionReceipt(ctx, tx, task, nil, time.Now())
	if err != nil || selected == nil || id == "" || id == row.ID {
		return nil, err
	}
	if row.Kind == ports.NoticeWatchdog && row.DedupeKey != "watchdog:"+selected.Occurrence {
		return nil, nil
	}
	switch selected.Deliveries[0].State {
	case ports.NoticeSent, ports.NoticeUnknown:
		return new(ports.NoticeCancelled), nil
	case ports.NoticePending, ports.NoticeClaimed:
		if row.Kind == ports.NoticeWatchdog {
			return new(ports.NoticePending), nil
		}
	}
	return nil, nil
}

func interventionError(state ports.NoticeState, code *ports.ErrorCode) ports.ErrorCode {
	if state == ports.NoticePending && code != nil && *code == ports.QueueOccupied {
		return ports.QueueOccupied
	}
	if code != nil {
		switch *code {
		case ports.TaskFailureMuted, ports.NoticeFailureCoalesced, ports.NotificationModeSuppressed,
			"REPOSITORY_MUTED", "NOTIFICATIONS_DISABLED", "INVALID_NOTICE_TARGET", "NO_ORIGIN_DESTINATION", "WATCHDOG_ALERT_INACTIVE", "FAILURE_INACTIVE":
			return *code
		}
	}
	if state == ports.NoticeUnknown {
		return "DELIVERY_UNCONFIRMED"
	}
	if state == ports.NoticeUnsupported {
		return "INVALID_NOTICE_TARGET"
	}
	return ""
}
