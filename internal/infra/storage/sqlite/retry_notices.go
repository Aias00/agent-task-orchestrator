package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func retryNoticeHistory(ctx context.Context, tx *sql.Tx, task ports.TaskID) (map[ports.RunID][]map[string]any, error) {
	type receipt struct {
		run         ports.RunID
		state       ports.NoticeState
		reason      *ports.ErrorCode
		at          float64
		destination string
	}
	rows, err := readRows(ctx, tx, func(row scanner) (receipt, error) {
		var r receipt
		err := row.Scan(&r.run, &r.state, &r.reason, &r.at, &r.destination)
		return r, err
	}, `SELECT r.id,CASE WHEN n.state='sent' AND coalesce(n.receipt_id,'')='' THEN 'unknown' ELSE n.state END,n.error,n.updated_at,
		CASE WHEN t.origin_kind='codex' AND n.target_session=t.origin_session_id THEN 'origin_codex' ELSE 'workbench' END
		FROM notifications n JOIN runs r ON r.task_id=n.task_id AND r.settled_at IS NOT NULL
		JOIN tasks t ON t.id=n.task_id
		WHERE n.task_id=? AND n.created_at>=r.settled_at AND
		(n.kind='failure' AND n.dedupe_key='failure:'||r.task_id||':'||r.id OR n.kind='watchdog' AND EXISTS (
			SELECT 1 FROM watchdog_alerts a WHERE a.task_id=r.task_id AND a.run_id=r.id
			AND a.code='UNHANDLED_FAILURE' AND n.dedupe_key='watchdog:'||a.id)) ORDER BY n.rowid`, task)
	if err != nil {
		return nil, err
	}
	result := make(map[ports.RunID][]map[string]any)
	for _, row := range rows {
		result[row.run] = append(result[row.run], map[string]any{"state": row.state, "destination": row.destination,
			"reason": interventionError(row.state, row.reason), "updated_at": record.Time(row.at).Format(time.RFC3339Nano)})
	}
	return result, nil
}

// Only the latest owner-fenced dispatch can explain a run's uncertain
// settlement. Historical fingerprints can also describe generic unknowns.
const retryFailureWitness = `SELECT json_extract(e.detail_json,'$.failure_cause'),
	json_extract(e.detail_json,'$.failure_binding_sha256') FROM events e
	WHERE e.task_id=? AND e.run_id=? AND e.kind='worker_failure_evidence' AND
	json_extract(e.detail_json,'$.dispatch_id')=(SELECT max(d.id) FROM events d
		WHERE d.task_id=e.task_id AND d.run_id=e.run_id AND d.kind='worker_dispatch_open' AND d.id<e.id
		AND NOT EXISTS (SELECT 1 FROM events later WHERE later.task_id=e.task_id AND later.run_id=e.run_id
			AND later.kind='worker_dispatch_open' AND later.id>e.id))
	ORDER BY e.id DESC LIMIT 1`

func retryFailure(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID) (ports.FailureCause, ports.SHA256, error) {
	var cause *ports.FailureCause
	var binding *ports.SHA256
	err := tx.QueryRowContext(ctx, retryFailureWitness, id, run).Scan(&cause, &binding)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil || cause == nil || !cause.Known() {
		return "", "", err
	}
	if binding != nil && contract.ValidSHA(*binding) {
		return *cause, *binding, nil
	}
	return *cause, "", nil
}

// At Begin, both normal failure notices and Observer fallback have passed
// currentness and receiver checks. Only a recorded send intent can cover a
// retry, so an obsolete pending notice cannot consume the next valid alert.
func (s *Local) coalesceRetryNotice(ctx context.Context, tx *sql.Tx, n noticeRow) (bool, error) {
	if n.Kind != ports.NoticeFailure && n.Kind != ports.NoticeWatchdog ||
		n.Origin.Kind != "codex" || n.Target == nil || !record.Equal(n.Target, n.Origin.SessionID) {
		return false, nil
	}
	var run ports.RunID
	var upper int64
	err := tx.QueryRowContext(ctx, `SELECT r.id,r.rowid FROM tasks t JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
		WHERE t.id=? AND t.status IN ('blocked','failed') AND NOT t.stop_requested AND r.phase='settled'
		AND r.outcome=t.status AND r.error_code=t.reason AND r.error_code='EXECUTION_UNKNOWN'
		AND (?='failure' AND ?='failure:'||t.id||':'||r.id OR ?='watchdog' AND EXISTS(
			SELECT 1 FROM watchdog_alerts a WHERE a.task_id=t.id AND a.run_id=r.id
			AND a.code='UNHANDLED_FAILURE' AND ?='watchdog:'||a.id))`,
		n.TaskID, n.Kind, n.DedupeKey, n.Kind, n.DedupeKey).Scan(&run, &upper)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cause, binding, err := retryFailure(ctx, tx, n.TaskID, run)
	if err != nil || binding == "" {
		return false, err
	}
	prior, err := coveringRetryNotice(ctx, tx, n, upper, cause, binding)
	if err != nil {
		return false, err
	}
	facts := map[string]any{"notice_id": n.ID, "failure_cause": cause, "failure_binding_sha256": binding}
	if prior != "" {
		facts["covered_by"] = prior
		if err = s.disposeNotice(ctx, tx, &n, ports.NoticeCancelled, new(ports.NoticeFailureCoalesced)); err != nil {
			return false, err
		}
	}
	_, err = s.event(ctx, tx, n.TaskID, &run, "retry_failure_delivery", facts)
	return prior != "", err
}

func coveringRetryNotice(ctx context.Context, tx *sql.Tx, n noticeRow, upper int64, cause ports.FailureCause, binding ports.SHA256) (ports.NoticeID, error) {
	seen := map[ports.TaskID]bool{}
	for id := n.TaskID; !seen[id]; {
		seen[id] = true
		var recovered int64
		// Recovery after a pinned ancestor run also closes that episode.
		err := tx.QueryRowContext(ctx, `SELECT coalesce(max(r.rowid),0) FROM runs r WHERE r.task_id=?
			AND (r.outcome IN ('completed','stopped','waiting_input','awaiting_acceptance') OR EXISTS (
				SELECT 1 FROM events e WHERE e.task_id=r.task_id AND e.run_id=r.id AND (
				e.kind='stop_observed' AND json_extract(e.detail_json,'$.state')='stopped' OR
				e.kind='worker_finished' AND json_extract(e.detail_json,'$.reported')=1
				AND json_extract(e.detail_json,'$.status')='completed')))`, id).Scan(&recovered)
		if err != nil {
			return "", err
		}
		var prior ports.NoticeID
		err = tx.QueryRowContext(ctx, `SELECT n.id FROM events e JOIN runs r ON r.id=e.run_id AND r.task_id=e.task_id
			JOIN notifications n ON n.id=json_extract(e.detail_json,'$.notice_id') AND n.task_id=e.task_id
			WHERE e.task_id=? AND e.kind='retry_failure_delivery' AND r.rowid>? AND r.rowid<=? AND n.id<>?
			AND lower(n.target_session)=lower(?) AND json_extract(e.detail_json,'$.failure_cause')=? AND json_extract(e.detail_json,'$.failure_binding_sha256')=?
			AND ((n.state='sent' AND coalesce(n.receipt_id,'')<>'') OR
				(n.state='unknown' AND json_extract(n.delivery_json,'$.attempt') IS NOT NULL))
			ORDER BY e.id DESC LIMIT 1`, id, recovered, upper, n.ID, n.Target, cause, binding).Scan(&prior)
		if !errors.Is(err, sql.ErrNoRows) {
			return prior, err
		}
		if recovered != 0 {
			return "", nil
		}
		var source ports.TaskID
		err = tx.QueryRowContext(ctx, `SELECT r.task_id,r.rowid FROM events e JOIN runs r
			ON r.id=json_extract(e.detail_json,'$.source.run_id') AND r.task_id=json_extract(e.detail_json,'$.source.task_id')
			JOIN tasks t ON t.id=r.task_id WHERE e.task_id=? AND e.kind='retry_predecessor'
			AND r.rowid<? AND t.repo_key=? AND t.repo_root=? AND NOT t.stop_requested`,
			id, upper, n.Repository.Key, n.Repository.Root).Scan(&source, &upper)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		id = source
	}
	return "", record.Error(ports.ErrStateCorrupt)
}
