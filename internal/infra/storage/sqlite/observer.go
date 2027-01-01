package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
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
		var detail, status, sampleError, diffError *string
		var revision *ports.Revision
		var complete bool
		e = tx.QueryRowContext(ctx, `SELECT revision,run_id,sampled_at,last_progress_at,metrics_json,evidence_complete,status,sample_error,diff_error FROM watchdog_state WHERE task_id=?`, id).
			Scan(&revision, &run, &at, &progress, &detail, &complete, &status, &sampleError, &diffError)
		if e == nil {
			if revision != nil {
				v.Revision = *revision
			}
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
			fields := map[string]json.RawMessage{}
			if detail != nil {
				if err := json.Unmarshal([]byte(*detail), &fields); err != nil {
					return record.Error(ports.ErrInvalidEvidence)
				}
			}
			if fields == nil {
				fields = map[string]json.RawMessage{}
			}
			for key, value := range map[string]*string{"status": status, "sample_error": sampleError, "diff_error": diffError} {
				if value != nil {
					fields[key], _ = json.Marshal(*value)
				}
			}
			if revision == nil {
				fields["revision_unavailable"] = json.RawMessage("true")
			}
			_ = json.Unmarshal(fields["generation"], &v.Task.Generation)
			if v.Run != nil {
				v.Run.Task.Generation = v.Task.Generation
			}
			v.Detail, e = json.Marshal(fields)
			if e != nil {
				return e
			}
			if sampleError != nil {
				v.State = ports.ObservationUnavailable
			}
			if complete && sampleError == nil {
				v.State = ports.ObservationWitnessed
			}
			sample = &v
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		alerts, e = readRows(ctx, tx, func(row scanner) (ports.WatchdogAlert, error) {
			a := ports.WatchdogAlert{TaskID: id}
			var at, first float64
			var resolved *float64
			var doc string
			e := row.Scan(&a.ID, &a.RunID, &a.Kind, &a.State, &doc, &at, &a.NoticeID, &a.NotificationState, &first, &resolved, &a.NotificationError)
			a.LastSeenAt = record.Time(at)
			a.FirstSeenAt = record.Time(first)
			if resolved != nil {
				v := record.Time(*resolved)
				a.ResolvedAt = &v
			}
			a.Detail = record.Document(doc)
			return a, e
		}, `SELECT a.id,a.run_id,a.code,a.state,a.evidence_json,a.last_seen,n.id,COALESCE(n.state,a.notification_state),a.first_seen,a.resolved_at,CASE WHEN n.id IS NULL THEN a.notification_error ELSE n.error END FROM watchdog_alerts a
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
		if t.Revision != v.Revision || !taskBindingMatches(t.Summary.Task, v.Task) {
			return record.Error(ports.ErrBindingChanged)
		}
		var run *ports.RunID
		if v.Run != nil {
			run = &v.Run.RunID
		}
		generation, e := watchdogGeneration(ctx, tx, t)
		if e != nil {
			return e
		}
		if !record.Equal(run, t.active) || !record.Equal(generation, v.Task.Generation) {
			return record.Error(ports.ErrBindingChanged)
		}
		var at any
		if v.ActivityAt != nil {
			at = record.Unix(*v.ActivityAt)
		}
		detail, sampleError, diffError, e := watchdogMetrics(ctx, tx, t, v)
		if e != nil {
			return e
		}
		fields := record.Get[record.Object](record.Object{"metrics": detail}, "metrics")
		if fields == nil {
			fields = record.Object{}
		}
		if e = fields.Set("source_instance", s.instance); e != nil {
			return e
		}
		if generation != nil {
			if e = fields.Set("generation", *generation); e != nil {
				return e
			}
		} else {
			delete(fields, "generation")
		}
		observed, e := record.JSON(fields)
		if e != nil {
			return e
		}
		result, e := tx.ExecContext(ctx, `INSERT INTO watchdog_state(task_id,revision,run_id,status,sampled_at,evidence_complete,last_progress_at,metrics_json,sample_error,diff_error)
			VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(task_id) DO UPDATE SET revision=excluded.revision,run_id=excluded.run_id,status=excluded.status,
			sampled_at=excluded.sampled_at,evidence_complete=excluded.evidence_complete,last_progress_at=excluded.last_progress_at,metrics_json=excluded.metrics_json,
			sample_error=excluded.sample_error,diff_error=excluded.diff_error
			WHERE watchdog_state.sampled_at IS NULL OR watchdog_state.sampled_at<excluded.sampled_at`,
			v.Task.ID, t.Revision, run, t.Summary.State, record.Unix(v.At), v.State == ports.ObservationWitnessed, at, observed, sampleError, diffError)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil {
			return e
		}
		if n == 0 {
			return record.Error(ports.ErrBindingChanged)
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

// The task creation timestamp lives in SQLite and is independent of observer
// startup. A terminal task needs a witnessed settlement to freeze its wall time.
func watchdogMetrics(ctx context.Context, tx *sql.Tx, t taskRow, v ports.WatchdogSample) (ports.JSONDocument, *string, *string, error) {
	if len(v.Detail) == 0 {
		return nil, nil, nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(v.Detail, &fields); err != nil {
		return nil, nil, nil, record.Error(ports.ErrInvalidEvidence)
	}
	var prior *float64
	if field, ok := fields["prior_sampled_at"]; ok {
		if json.Unmarshal(field, &prior) != nil || prior == nil || *prior < 0 {
			return nil, nil, nil, record.Error(ports.ErrInvalidEvidence)
		}
		var stored *float64
		err := tx.QueryRowContext(ctx, `SELECT sampled_at FROM watchdog_state WHERE task_id=?`, v.Task.ID).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil, err
		}
		if stored == nil && *prior != 0 || stored != nil && (*prior == 0 || math.Abs(*stored-*prior) >= 0.000001) {
			return nil, nil, nil, record.Error(ports.ErrBindingChanged)
		}
	}
	var d struct {
		Progress  string
		Failed    bool
		DiffError *string
	}
	_ = json.Unmarshal(fields["observer_progress"], &d.Progress)
	_ = json.Unmarshal(fields["sample_unavailable"], &d.Failed)
	_ = json.Unmarshal(fields["diff_error"], &d.DiffError)
	if d.Failed {
		code := "SAMPLE_UNAVAILABLE"
		return v.Detail, &code, d.DiffError, nil
	}
	if d.Progress == "" {
		return v.Detail, nil, d.DiffError, nil
	}
	var created float64
	var settled *float64
	err := tx.QueryRowContext(ctx, `SELECT created_at,
		(SELECT settled_at FROM runs WHERE task_id=tasks.id ORDER BY rowid DESC LIMIT 1)
		FROM tasks WHERE id=?`, v.Task.ID).Scan(&created, &settled)
	if err != nil {
		return nil, nil, nil, err
	}
	end := record.Unix(v.At)
	fields["wall_seconds"] = json.RawMessage("null")
	if t.Summary.State == "completed" || t.Summary.State == "stopped" {
		if settled == nil {
			end = 0
		} else {
			end = *settled
		}
	}
	if created > 0 && end >= created && end <= record.Unix(v.At) {
		fields["wall_seconds"], err = json.Marshal(end - created)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	raw, err := json.Marshal(fields)
	return raw, nil, d.DiffError, err
}

// A local admitted child has a generation tied to its current spec and worktree.
// Cluster placement and node generation are resolved by their own authority.
func watchdogGeneration(ctx context.Context, tx *sql.Tx, t taskRow) (*ports.Generation, error) {
	binding, err := watchdogBinding(ctx, tx, t)
	return binding.Generation, err
}

func watchdogBinding(ctx context.Context, tx *sql.Tx, t taskRow) (ports.TaskBinding, error) {
	binding := t.Summary.Task
	if t.Origin.Kind != "child_task" || t.Worktree == nil {
		return binding, nil
	}
	var parent ports.TaskID
	var name string
	var generation ports.Generation
	err := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.parent_task_id'),
		json_extract(detail_json,'$.child_name'),json_extract(detail_json,'$.generation') FROM events
		WHERE task_id=? AND kind='dependency_manifest' AND json_extract(detail_json,'$.version')=1
		AND json_extract(detail_json,'$.producer') IN ('parent_admission','parent_readmission')
		AND json_extract(detail_json,'$.spec_sha256')=? AND json_extract(detail_json,'$.worktree')=?
		AND json_extract(detail_json,'$.repo_key')=? AND json_extract(detail_json,'$.repo_root')=?
		ORDER BY id DESC LIMIT 1`, binding.ID, t.Spec.Digest, t.Worktree.Path, binding.Repository.Key, binding.Repository.Root).Scan(&parent, &name, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return binding, nil
	}
	if err != nil {
		return binding, err
	}
	if generation < 0 || !taskIDPattern.MatchString(string(parent)) || name == "" || record.StableTaskID(parent, name) != binding.ID {
		return binding, record.Error(ports.ErrInvalidEvidence)
	}
	binding.ParentID, binding.ChildName, binding.Generation = &parent, name, &generation
	if name == record.Final {
		binding.Kind = ports.FinalTask
	}
	return binding, nil
}

// WatchdogTarget reads the task revision and active run from one snapshot.
func (s *Local) WatchdogTarget(ctx context.Context, id ports.TaskID) (row ports.TaskRecord, active *ports.RunRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		binding, err := watchdogBinding(ctx, tx, t)
		if err != nil {
			return err
		}
		t.Summary.Task = binding
		if t.Product != nil {
			t.Product.Run.Task = binding
		}
		if t.Acceptance != nil {
			t.Acceptance.Task = binding
		}
		row = t.TaskRecord
		if t.active != nil {
			run, err := s.run(ctx, tx, t, *t.active)
			if err != nil {
				return err
			}
			active = &run
		}
		return nil
	})
	return
}

// WatchdogACPProcesses exposes only the active ACP bridge and peer identities.
func (s *Local) WatchdogACPProcesses(ctx context.Context, task ports.TaskID, run ports.RunID) (bridge *ports.ProcessIdentity, peers []ports.ProcessIdentity, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var raw string
		e := tx.QueryRowContext(ctx, `SELECT launch_json FROM acpx_reviews WHERE task_id=? AND run_id=? AND bridge_closed=0 AND launch_json IS NOT NULL ORDER BY rowid DESC LIMIT 1`, task, run).Scan(&raw)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		launch, e := record.Decode[acpLaunch](raw)
		if e != nil {
			return e
		}
		if launch.PID < 1 || launch.PGID != launch.PID || launch.Birth == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		bridge = &ports.ProcessIdentity{PID: launch.PID, Birth: launch.Birth}
		for pid, birth := range launch.Witnesses {
			if pid > 0 && pid != launch.PID && birth != "" {
				peers = append(peers, ports.ProcessIdentity{PID: pid, Birth: birth})
			}
		}
		slices.SortFunc(peers, func(a, b ports.ProcessIdentity) int { return cmp.Compare(a.PID, b.PID) })
		return nil
	})
	return
}

// ActiveAlertCounts excludes resolved history and notification attempts.
func (s *Local) ActiveAlertCounts(ctx context.Context) (map[ports.TaskID]int, error) {
	counts := make(map[ports.TaskID]int)
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT task_id,count(*) FROM watchdog_alerts WHERE state='active' GROUP BY task_id")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id ports.TaskID
			var count int
			if err := rows.Scan(&id, &count); err != nil {
				return err
			}
			counts[id] = count
		}
		return rows.Err()
	})
	return counts, err
}
