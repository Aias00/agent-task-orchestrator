package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.WatchdogTx = (*Local)(nil)

func (s *Local) ReadWatchdog(ctx context.Context, id ports.TaskID) (sample *ports.WatchdogSample, alerts []ports.WatchdogAlert, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		v := ports.WatchdogSample{Task: t.Summary.Task, State: ports.ObservationUnknown}
		var at, progress *float64
		var run *ports.RunID
		var detail *string
		var complete bool
		e = tx.QueryRowContext(ctx, `SELECT run_id,sampled_at,last_progress_at,metrics_json,evidence_complete FROM watchdog_state WHERE task_id=?`, id).
			Scan(&run, &at, &progress, &detail, &complete)
		if e == nil {
			if run != nil {
				v.Run = &ports.RunBinding{Task: t.Summary.Task, RunID: *run}
			}
			if at != nil {
				v.At = record.Time(*at)
			}
			if progress != nil {
				p := record.Time(*progress)
				v.ActivityAt = &p
			}
			if detail != nil {
				v.Detail = record.Document(*detail)
			}
			if complete {
				v.State = ports.ObservationWitnessed
			}
			sample = &v
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		alerts, e = readRows(ctx, tx, func(row scanner) (ports.WatchdogAlert, error) {
			a := ports.WatchdogAlert{TaskID: id}
			var at float64
			var doc string
			e := row.Scan(&a.ID, &a.RunID, &a.Kind, &a.State, &doc, &at, &a.NoticeID)
			a.LastSeenAt = record.Time(at)
			a.Detail = record.Document(doc)
			return a, e
		}, `SELECT a.id,a.run_id,a.code,a.state,a.evidence_json,a.last_seen,n.id FROM watchdog_alerts a
			LEFT JOIN notifications n ON n.task_id=a.task_id AND n.kind='watchdog' AND n.dedupe_key='watchdog:'||a.id
			WHERE a.task_id=? ORDER BY a.first_seen,a.id`, id)
		return e
	})
	return
}

func (s *Local) SaveWatchdog(ctx context.Context, v ports.WatchdogSample, alerts []ports.WatchdogAlert) error {
	if v.At.IsZero() || (len(v.Detail) > 0 && !json.Valid(v.Detail)) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, v.Task.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, v.Task) {
			return record.Error(ports.ErrBindingChanged)
		}
		var run *ports.RunID
		if v.Run != nil {
			run = &v.Run.RunID
		}
		if !record.Equal(run, t.active) {
			return record.Error(ports.ErrBindingChanged)
		}
		var at any
		if v.ActivityAt != nil {
			at = record.Unix(*v.ActivityAt)
		}
		result, e := tx.ExecContext(ctx, `INSERT INTO watchdog_state(task_id,revision,run_id,status,sampled_at,evidence_complete,last_progress_at,metrics_json)
			VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(task_id) DO UPDATE SET revision=excluded.revision,run_id=excluded.run_id,status=excluded.status,
			sampled_at=excluded.sampled_at,evidence_complete=excluded.evidence_complete,last_progress_at=excluded.last_progress_at,metrics_json=excluded.metrics_json
			WHERE watchdog_state.sampled_at IS NULL OR watchdog_state.sampled_at<excluded.sampled_at`,
			v.Task.ID, t.Revision, run, t.Summary.State, record.Unix(v.At), v.State == ports.ObservationWitnessed, at, record.Value(v.Detail))
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil || n == 0 {
			return e
		}
		for _, a := range alerts {
			if a.TaskID != v.Task.ID || a.ID == "" || !json.Valid(a.Detail) {
				return record.Error(ports.ErrBindingChanged)
			}
			var resolved any
			if a.State == "resolved" {
				resolved = record.Unix(a.LastSeenAt)
			}
			if e = affectedRow(tx, ctx, ports.ErrBindingChanged, `INSERT INTO watchdog_alerts(id,task_id,run_id,code,state,evidence_json,first_seen,last_seen,resolved_at)
				VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state,evidence_json=excluded.evidence_json,
				last_seen=excluded.last_seen,resolved_at=excluded.resolved_at WHERE watchdog_alerts.task_id=excluded.task_id
				AND watchdog_alerts.run_id IS excluded.run_id AND watchdog_alerts.code=excluded.code`,
				a.ID, a.TaskID, a.RunID, a.Kind, a.State, string(a.Detail), record.Unix(a.LastSeenAt), record.Unix(a.LastSeenAt), resolved); e != nil {
				return e
			}
		}
		return nil
	})
}
