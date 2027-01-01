package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	taskFailureMutedEvent   = "task_failure_notifications_muted"
	taskFailureUnmutedEvent = "task_failure_notifications_unmuted"
)

// Use the task event ledger so this policy survives run changes and existing
// databases can use it without a schema migration or a task revision change.
func taskFailureMuted(ctx context.Context, tx *sql.Tx, id ports.TaskID) (muted bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((
		SELECT kind=? FROM events WHERE task_id=t.id AND kind IN (?,?) ORDER BY id DESC LIMIT 1
	),0) FROM tasks t WHERE t.id=?`, taskFailureMutedEvent, taskFailureMutedEvent, taskFailureUnmutedEvent, id).Scan(&muted)
	return
}

func (s *Local) TaskFailureMuted(ctx context.Context, id ports.TaskID) (muted bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var err error
		muted, err = taskFailureMuted(ctx, tx, id)
		return err
	})
	return
}

func (s *Local) SetTaskFailureMuted(ctx context.Context, id ports.TaskID, muted bool) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		previous, err := taskFailureMuted(ctx, tx, id)
		if err != nil {
			return err
		}
		if previous != muted {
			kind := taskFailureUnmutedEvent
			if muted {
				kind = taskFailureMutedEvent
			}
			if _, err := s.event(ctx, tx, id, nil, kind, struct{}{}); err != nil {
				return err
			}
		}
		if !muted {
			return nil
		}

		// Consume unsent notices in the same transaction as the policy change.
		// Begin writes send intent under the same SQLite writer lock.
		rows, err := readRows(ctx, tx, scanNotice, noticeSelect+` AND n.task_id=? AND t.origin_kind='codex'
			AND n.target_session=t.origin_session_id AND n.state IN ('pending','claimed')
			AND (n.kind='failure' OR (n.kind=? AND n.dedupe_key LIKE ?) OR
				(n.kind='watchdog' AND `+unhandledFailureNotice("n.task_id", "n.dedupe_key")+`))`,
			id, ports.NoticeFollowUp, localFailureFollowThroughPrefix+"%", ports.WatchdogUnhandledFailure)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if queueUUID.MatchString(*row.Target) {
				if err := s.disposeNotice(ctx, tx, &row, ports.NoticeMuted, new(ports.TaskFailureMuted)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// A watchdog notice binds to one durable alert. Its code distinguishes a
// failure fallback from stall and other watchdog notices.
func unhandledFailureNotice(taskID, dedupeKey string) string {
	return `EXISTS(SELECT 1 FROM watchdog_alerts a
		WHERE a.task_id=` + taskID + ` AND 'watchdog:'||a.id=` + dedupeKey + ` AND a.code=?)`
}

func failureNoticeMuted(ctx context.Context, tx *sql.Tx, n ports.Notification) (bool, error) {
	if n.Target == nil || !queueUUID.MatchString(*n.Target) {
		return false, nil
	}
	switch n.Kind {
	case ports.NoticeFailure, ports.NoticeWatchdog:
	case ports.NoticeFollowUp:
		if !strings.HasPrefix(n.DedupeKey, localFailureFollowThroughPrefix) {
			return false, nil
		}
	default:
		return false, nil
	}
	muted, err := taskFailureMuted(ctx, tx, n.TaskID)
	if err != nil || !muted {
		return false, err
	}
	if n.Kind == ports.NoticeWatchdog {
		var failure bool
		if err := tx.QueryRowContext(ctx, "SELECT "+unhandledFailureNotice("?", "?"), n.TaskID, n.DedupeKey,
			ports.WatchdogUnhandledFailure).Scan(&failure); err != nil || !failure {
			return false, err
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT origin_kind='codex' AND origin_session_id IS ?
		FROM tasks WHERE id=?`, n.Target, n.TaskID).Scan(&muted)
	return muted, err
}
