package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Public task IDs and delivery state live in this ledger even for a peer.
// Avoid task saves here: editing a preference must not renew the observation,
// change the task version, or relinquish the current scheduler's lease.
func (s *Controller) TaskFailureMuted(ctx context.Context, id ports.TaskID) (muted bool, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		t, e := s.task(tx, id)
		muted = t.FailureMuted
		return e
	})
	return
}

func (s *Controller) SetTaskFailureMuted(ctx context.Context, id ports.TaskID, muted bool) error {
	return s.transaction(ctx, true, func(tx controllerTx) error {
		t, err := s.task(tx, id)
		if err != nil || muted == t.FailureMuted {
			return err
		}
		// Preserve the disposition even if the observer is offline throughout
		// the mute interval. An explicit unmute applies to later executions.
		run := t.MutedFailureRun
		if muted && failedState(t.Status) {
			var observed record.ClusterObservation
			if t.Snapshot != nil {
				if err := json.Unmarshal(t.Snapshot.Document, &observed); err != nil {
					return err
				}
			}
			run = observed.Execution.Run
			if run == nil {
				run = new(ports.RunID(""))
			}
		}
		if err = tx.exec(`UPDATE tasks SET document=json_set(document,'$.failure_muted',json(?),'$.muted_failure_run',?) WHERE id=?`,
			strconv.FormatBool(muted), run, id); err != nil || !muted {
			return err
		}
		// AdvanceBoardNotice uses this same writer. A pending intent and a
		// policy change have one serialization point, including across CLIs.
		return tx.exec(`UPDATE notification_outbox SET state='cancelled',event=json_set(event,'$.delivery_issue',?,'$.updated_at',?)
			WHERE route_id=? AND state='pending' AND json_extract(event,'$.kind') IN (?,?)`,
			ports.TaskFailureMuted, time.Now().UTC().Format(time.RFC3339Nano), contract.SubmissionRouteID(id), ports.BoardNoticeFailed, ports.BoardNoticeBlocked)
	})
}

// Blocked runs are resumable failures in the original outbox. Their workbench
// and explicit subscription event remains "blocked".
func failedState(state ports.TaskState) bool {
	return state == "blocked" || state == "failed" || state == "invalidated"
}

func originFailureMuted(q record.NotificationQuery, event ports.BoardNotice) (bool, error) {
	var muted bool
	err := q.Row(`SELECT EXISTS (SELECT 1 FROM tasks WHERE id=? AND (coalesce(json_extract(document,'$.failure_muted'),0)
		OR coalesce(json_extract(document,'$.muted_failure_run')=coalesce(?,''),false)))`, event.TaskID, event.RunID).Scan(&muted)
	return muted, err
}

func (s *Controller) NotificationCounts(ctx context.Context) (counts map[ports.NoticeState]int64, expired int64, err error) {
	counts = map[ports.NoticeState]int64{}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		rows, e := tx.QueryContext(ctx, `SELECT o.state, json_extract(o.event,'$.delivery_issue'),
			count(*) FILTER (WHERE json_extract(o.event,'$.summary_of') IS NULL),
			count(DISTINCT CASE WHEN json_extract(o.event,'$.summary_of') IS NOT NULL AND o.receipt<>'' THEN o.receipt END)
			FROM notification_outbox o JOIN notification_routes r ON r.id=o.route_id
			WHERE length(o.id)=64 AND r.owner='@local' AND r.channel='codex'
			GROUP BY o.state,json_extract(o.event,'$.delivery_issue')`)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var state ports.NoticeState
			var issue sql.NullString
			var count, summaries int64
			if e = rows.Scan(&state, &issue, &count, &summaries); e != nil {
				return e
			}
			switch {
			case state == "uncertain":
				state = ports.NoticeUnknown
			case state == ports.NoticeCancelled && issue.String == string(ports.TaskFailureMuted):
				state = ports.NoticeMuted
			case state == ports.NoticeCancelled && issue.String == string(ports.CompletionExpired):
				expired += count
			}
			counts[state] += count + summaries
		}
		return rows.Err()
	})
	return
}
