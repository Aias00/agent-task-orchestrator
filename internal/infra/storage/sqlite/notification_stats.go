package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type NotificationStats struct {
	Scope                 string                                               `json:"scope"`
	Since                 time.Time                                            `json:"since"`
	Until                 time.Time                                            `json:"until"`
	AsOf                  time.Time                                            `json:"as_of"`
	Basis                 string                                               `json:"basis"`
	Categories            map[ports.NoticeCategory]map[ports.NoticeState]int64 `json:"categories"`
	DuplicateSuppressions *int64                                               `json:"confirmed_duplicate_suppressions"`
	DuplicateCoverage     string                                               `json:"duplicate_coverage"`
	Read                  *int64                                               `json:"read"`
	ControllerTakeover    *int64                                               `json:"controller_takeover"`
	Suggestions           []string                                             `json:"suggestions"`
}

func (s *Local) NotificationStats(ctx context.Context, since, until, now time.Time) (NotificationStats, error) {
	out := NotificationStats{
		Scope: "local_task_notification_outbox", Since: since.UTC(), Until: until.UTC(), AsOf: now.UTC(),
		Basis: "retained_rows_by_latest_disposition_time", DuplicateCoverage: "recorded_dispositions_only",
		Categories: make(map[ports.NoticeCategory]map[ports.NoticeState]int64), Suggestions: []string{},
	}
	for _, category := range []ports.NoticeCategory{ports.NoticeDecisionCategory, ports.NoticeExceptionCategory,
		ports.NoticeDeliveryCategory, ports.NoticeProgressCategory, ports.NoticeUnclassifiedCategory} {
		out.Categories[category] = make(map[ports.NoticeState]int64)
	}
	if !since.Before(until) || until.After(now) {
		return out, record.Error(ports.ErrUsage)
	}
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `WITH retained AS (
			SELECT n.kind, n.error, CASE
				WHEN n.state='sent' AND COALESCE(n.receipt_id,'')='' THEN 'unknown'
				WHEN n.state IN ('pending','claimed','unknown','sent','muted','cancelled','unsupported') THEN n.state
				ELSE 'unknown' END AS state,
			CASE WHEN n.kind IN ('completion','failure','parent_task_blocked') THEN (
				SELECT json_extract(e.detail_json,'$.category') FROM events e
				WHERE e.task_id=n.task_id AND e.kind='notification_enqueued' AND json_extract(e.detail_json,'$.notice_id')=n.id
				ORDER BY e.id LIMIT 1) END AS recorded_category
			FROM notifications n WHERE n.updated_at>=? AND n.updated_at<?
		), categorized AS (
			SELECT state, error, CASE
				WHEN recorded_category IN ('decision','exception','delivery') THEN recorded_category
				WHEN kind IN ('question','parent_task_waiting_input') THEN 'decision'
				WHEN kind IN ('failure','parent_task_blocked','stopped','watchdog','controller_follow_up','parent_task_follow_up','parent_task_execution_unknown') THEN 'exception'
				WHEN kind IN ('completion_summary','parent_task_completion') THEN 'delivery'
				WHEN kind='progress' THEN 'progress'
				ELSE 'unclassified' END AS category FROM retained
		)
		SELECT category,state,count(*),sum(CASE WHEN state='cancelled' AND error IN ('FAILURE_COALESCED','ORIGIN_PREFERRED')
			THEN 1 ELSE 0 END) FROM categorized GROUP BY category,state`, record.Unix(since), record.Unix(until))
		if err != nil {
			return err
		}
		defer rows.Close()
		var suppressed, uncertain, confirmed int64
		for rows.Next() {
			var category ports.NoticeCategory
			var state ports.NoticeState
			var count, duplicates int64
			if err := rows.Scan(&category, &state, &count, &duplicates); err != nil {
				return err
			}
			out.Categories[category][state] = count
			suppressed += duplicates
			if state == ports.NoticeUnknown {
				uncertain += count
			}
			if state == ports.NoticeSent {
				confirmed += count
			}
		}
		if suppressed > 0 {
			out.DuplicateSuppressions = &suppressed
		}
		if uncertain > 0 {
			out.Suggestions = append(out.Suggestions, "reconcile_uncertain_delivery_receipts")
		}
		if progress := out.Categories[ports.NoticeProgressCategory][ports.NoticeSent]; progress > 0 && progress >= confirmed-progress {
			out.Suggestions = append(out.Suggestions, "consider_milestone_or_quiet_mode")
		}
		return rows.Err()
	})
	return out, err
}
