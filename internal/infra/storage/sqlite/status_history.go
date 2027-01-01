package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type historicalRun struct {
	id                ports.RunID
	kind              ports.RunKind
	phase             ports.RunState
	outcome           *string
	code              *ports.ErrorCode
	created           float64
	settled           *float64
	timeout           *int64
	source            *string
	timedOut          bool
	ownerAt, workerAt *float64
}

// StatusHistory reads legacy columns and snapshot events in one read transaction.
func (s *Local) StatusHistory(ctx context.Context, row ports.TaskRecord) (history []map[string]any, repeated map[string]any, err error) {
	history = []map[string]any{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		id := row.Summary.Task.ID
		runs, err := readRows(ctx, tx, func(scan scanner) (historicalRun, error) {
			var r historicalRun
			err := scan.Scan(&r.id, &r.kind, &r.phase, &r.outcome, &r.code, &r.created, &r.settled, &r.timeout, &r.source, &r.timedOut, &r.ownerAt, &r.workerAt)
			return r, err
		}, `SELECT id,kind,phase,outcome,error_code,created_at,settled_at,timeout_seconds,timeout_source,
			coalesce(worker_timed_out,0), milestones.owner_at, milestones.worker_at
 FROM runs LEFT JOIN (
   SELECT run_id,min(CASE WHEN kind='runtime_run_owner' THEN created_at END) AS owner_at,
          min(CASE WHEN kind='worker_started' THEN created_at END) AS worker_at
   FROM events WHERE task_id=? AND kind IN ('runtime_run_owner','worker_started') GROUP BY run_id
 ) AS milestones ON milestones.run_id=runs.id WHERE runs.task_id=? ORDER BY runs.rowid`, id, id)
		if err != nil {
			return err
		}
		type selected struct {
			run    ports.RunID
			at     float64
			rev    *ports.Revision
			digest *ports.SHA256
		}
		snapshots, err := readRows(ctx, tx, func(scan scanner) (selected, error) {
			var v selected
			err := scan.Scan(&v.run, &v.at, &v.rev, &v.digest)
			return v, err
		}, `SELECT e.run_id,e.created_at,
			CASE WHEN json_type(e.detail_json,'$.revision')='integer' THEN json_extract(e.detail_json,'$.revision') END,
			CASE WHEN json_type(e.detail_json,'$.sha256')='text' THEN json_extract(e.detail_json,'$.sha256') END
			FROM events e JOIN runs r ON r.id=e.run_id AND r.task_id=e.task_id
			WHERE e.task_id=? AND e.kind='task_input_snapshot' ORDER BY e.id`, id)
		if err != nil {
			return err
		}
		input := make(map[ports.RunID]map[string]any)
		for _, snap := range snapshots {
			delete(input, snap.run)
			if snap.rev != nil && *snap.rev >= 0 && snap.digest != nil && contract.ValidSHA(*snap.digest) {
				input[snap.run] = map[string]any{"revision": *snap.rev, "sha256": *snap.digest, "at": snap.at}
			}
		}
		deliveries, err := retryNoticeHistory(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, r := range runs {
			entry := map[string]any{"run_id": r.id, "kind": r.kind, "phase": r.phase,
				"outcome": r.outcome, "error_code": publicCode(r.code), "created_at": r.created, "settled_at": r.settled,
				"timeout_seconds": r.timeout, "timeout_source": timeoutSource(r.source), "worker_timed_out": r.timedOut, "input_snapshot": input[r.id]}
			if r.ownerAt != nil {
				entry["owner_at"] = *r.ownerAt
			}
			if r.workerAt != nil {
				entry["first_worker_at"] = *r.workerAt
			}
			if r.code != nil && *r.code == ports.ErrExecutionUnknown {
				cause, _, err := retryFailure(ctx, tx, id, r.id)
				if err != nil {
					return err
				}
				if cause != "" {
					entry["failure_cause"] = cause
				}
			}
			if len(deliveries[r.id]) != 0 {
				entry["failure_notices"] = deliveries[r.id]
			}
			history = append(history, entry)
		}
		repeated = repeatedTimeout(runs)
		return nil
	})
	return
}

func timeoutSource(source *string) any {
	if source := knownTimeoutSource(source); source != nil {
		return *source
	}
	return nil
}

func knownTimeoutSource(source *string) *string {
	if source != nil {
		switch *source {
		case "spec", "default", "resume_override", "legacy", "not_applicable":
			return source
		}
	}
	return nil
}

// ReviewFailureDetail reads guidance only for an exhausted review format
// retry on the active run. Historical generic next_step text is not trusted.
func (s *Local) ReviewFailureDetail(ctx context.Context, task ports.TaskID, run ports.RunID) (detail string, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		e := tx.QueryRowContext(ctx, `SELECT COALESCE(t.next_step,'') FROM tasks t
			WHERE t.id=? AND t.active_run_id=? AND t.status='blocked' AND t.reason='INVALID_PROTOCOL'
			AND EXISTS(SELECT 1 FROM events e WHERE e.task_id=t.id AND e.run_id=t.active_run_id
				AND e.kind='review_failed' AND json_extract(e.detail_json,'$.format_attempts')=3
				AND json_extract(e.detail_json,'$.detail')=t.next_step)`, task, run).Scan(&detail)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	})
	return detail, err
}

// WorkerPreExecutionDetail reads public guidance witnessed by the active run's failure evidence.
func (s *Local) WorkerPreExecutionDetail(ctx context.Context, task ports.TaskID, run ports.RunID) (detail string, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		e := tx.QueryRowContext(ctx, `SELECT t.next_step FROM tasks t
			WHERE t.id=? AND t.active_run_id=? AND t.status='blocked' AND t.stop_requested=0
			AND EXISTS(SELECT 1 FROM events e WHERE e.task_id=t.id AND e.run_id=t.active_run_id
				AND e.kind='worker_failure_evidence' AND json_extract(e.detail_json,'$.code')=t.reason
				AND json_extract(e.detail_json,'$.phase')='pre_execution'
				AND json_extract(e.detail_json,'$.execution')='none' AND json_extract(e.detail_json,'$.side_effects')='none'
				AND json_extract(e.detail_json,'$.detail')=t.next_step)`, task, run).Scan(&detail)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	})
	return detail, err
}

func publicCode(code *ports.ErrorCode) any {
	if code != nil && noticeReason.MatchString(string(*code)) {
		return *code
	}
	return nil
}

func repeatedTimeout(runs []historicalRun) map[string]any {
	var streak []historicalRun
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if r.kind == ports.RunRecheck || r.phase != ports.RunSettled {
			continue
		}
		if (r.kind != ports.RunInitial && r.kind != ports.RunResume) || !r.timedOut || r.outcome == nil ||
			*r.outcome != "blocked" || r.code == nil || *r.code != "TIMEOUT" || r.timeout == nil ||
			(len(streak) != 0 && *r.timeout != *streak[0].timeout) {
			break
		}
		streak = append(streak, r)
	}
	if len(streak) < 2 {
		return nil
	}
	var sources []any
	seen := map[any]bool{}
	for i := len(streak) - 1; i >= 0; i-- {
		src := timeoutSource(streak[i].source)
		if !seen[src] {
			sources = append(sources, src)
			seen[src] = true
		}
	}
	return map[string]any{"count": len(streak), "timeout_seconds": *streak[0].timeout, "timeout_source": timeoutSource(streak[0].source),
		"timeout_sources": sources, "first_run_id": streak[len(streak)-1].id, "last_run_id": streak[0].id}
}

// ExecutionUncertainty follows the dispatch and native-input gates used by
// execution control, while exposing only fixed labels and durable references.
func (s *Local) ExecutionUncertainty(ctx context.Context, task ports.TaskID, active *ports.RunID) (out map[string]any, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var event ports.EventID
		var run *ports.RunID
		var kind, detail string
		err := tx.QueryRowContext(ctx, `SELECT id,run_id,kind,detail_json FROM events
			WHERE task_id=? AND kind IN ('worker_dispatch_open','worker_dispatch_resolved','worker_failure_evidence',
			'verification_dispatch_open','verification_dispatch_resolved') ORDER BY id DESC LIMIT 1`, task).Scan(&event, &run, &kind, &detail)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT e.id,e.run_id FROM events e WHERE e.task_id=? AND e.kind='worker_started'
				AND NOT EXISTS(SELECT 1 FROM events f WHERE f.task_id=e.task_id AND f.run_id=e.run_id
				AND f.kind='worker_finished' AND f.id>e.id) ORDER BY e.id DESC LIMIT 1`, task).Scan(&event, &run)
			if err == nil {
				out = map[string]any{"event_id": event, "run_id": run, "execution": "unknown", "side_effects": "unknown", "source": "legacy_worker_start"}
				return nil
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		facts, decodeErr := record.Decode[record.Object](detail)
		execution := record.Get[string](facts, "execution")
		if kind == "worker_dispatch_open" || kind == "verification_dispatch_open" ||
			kind == "worker_failure_evidence" && (execution == "" || execution == "unknown") {
			if decodeErr != nil {
				return decodeErr
			}
			out = map[string]any{"event_id": event, "run_id": run, "dispatch_kind": kind, "execution": "unknown", "side_effects": "unknown"}
			switch source := record.Get[string](facts, "source"); source {
			case "stderr", "stdout_diagnostic", "terminal_error", "adapter", "worker", "verify", "review", "reviewer", "recheck", "host_checks":
				out["source"] = source
			}
			if code := publicCode(record.Get[*ports.ErrorCode](facts, "code")); code != nil {
				out["code"] = code
			}
			return nil
		}
		var pending bool
		if err := tx.QueryRowContext(ctx, nativePending, task).Scan(&pending); err != nil {
			return err
		}
		if pending {
			out = map[string]any{"code": ports.ErrInputDeliveryUnknown, "run_id": active}
		}
		return nil
	})
	return
}
