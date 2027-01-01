package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.LocalRunTx = (*Local)(nil)

func taskBindingMatches(current, provided ports.TaskBinding) bool {
	return current.ID == provided.ID && (provided.Repository.Key == "" || provided.Repository.Key == current.Repository.Key) &&
		(provided.Repository.Root == "" || provided.Repository.Root == current.Repository.Root)
}

func (s *Local) transitionRun(ctx context.Context, c ports.RunClaim, claim bool) (out ports.RunRecord, err error) {
	if c.Identity.PID < 1 || c.Identity.Birth == "" {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, c.TaskID)
		if e != nil {
			return e
		}
		if t.Stop || t.active == nil || *t.active != c.RunID {
			return record.Error(ports.ErrStopped)
		}
		r, e := s.run(ctx, tx, t, c.RunID)
		if e != nil {
			return e
		}
		if r.Launch != nil && (r.Launch.Intent.Token != c.LaunchToken || r.Launch.Receipt.State != "" ||
			(claim && r.State != ports.RunRunning)) || r.Launch == nil && c.LaunchToken != "" {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.State == ports.RunRunning && (r.Executor == nil || *r.Executor != c.Identity) {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.State != ports.RunRunning && r.State != ports.RunLaunching {
			return record.Error(ports.ErrStopped)
		}
		// The native PID/birth is also the preparation's owner witness.
		// Authorization failure rolls it back with the rest of this write.
		if r.State == ports.RunLaunching {
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE runs SET phase='running',pid=?,pid_identity=? WHERE id=? AND phase='launching'", c.Identity.PID, c.Identity.Birth, c.RunID); e != nil {
				return e
			}
		}
		if claim || r.State == ports.RunLaunching {
			if e = s.authorizePreparedRetry(ctx, tx, t, &r, c.Identity); e != nil {
				return e
			}
		}
		if claim {
			var exists bool
			if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='runtime_run_owner')`, c.TaskID, c.RunID).Scan(&exists); e != nil {
				return e
			}
			if exists {
				return record.Error(ports.ErrBusy)
			}
			if _, e = s.event(ctx, tx, c.TaskID, &c.RunID, "runtime_run_owner", map[string]any{"pid": c.Identity.PID, "startup_identity": c.Identity.Birth,
				"version": c.RuntimeVersion, "execution_policy": ports.ObserverOnly, "schema_version": ports.LocalSchemaVersion, "handover_protocol": ports.RuntimeHandoverVersion, "role": "executor", "reported_at": record.Now()}); e != nil {
				return e
			}
			if c.EnvironmentScope != "" {
				declared := contract.DeclaredRunEnvironment(t.Spec.Contract)
				if _, e = s.event(ctx, tx, c.TaskID, &c.RunID, ports.RunEnvironmentSamplingEvent,
					ports.RunProcessEvent{Version: 1, Scope: c.EnvironmentScope, Declared: &declared}); e != nil {
					return e
				}
			}
		}
		if r.State == ports.RunLaunching {
			if e = affectedRow(tx, ctx, ports.ErrStopped, `UPDATE tasks SET status='running',reason=NULL,revision=revision+1,updated_at=?
				WHERE id=? AND active_run_id=? AND stop_requested=0`, record.Now(), c.TaskID, c.RunID); e != nil {
				return e
			}
			if e := s.markBoardPhase(ctx, tx, c.TaskID); e != nil {
				return e
			}
		}
		out, e = s.run(ctx, tx, t, c.RunID)
		return e
	})
	return
}

func (s *Local) MarkRunStarted(ctx context.Context, c ports.RunClaim) error {
	_, err := s.transitionRun(ctx, c, false)
	return err
}

func (s *Local) ClaimRun(ctx context.Context, c ports.RunClaim) (ports.RunRecord, error) {
	return s.transitionRun(ctx, c, true)
}

func (s *Local) owned(ctx context.Context, tx *sql.Tx, b ports.RunBinding, allowStop bool) (taskRow, ports.RunRecord, error) {
	t, err := s.task(ctx, tx, b.Task.ID)
	if err != nil {
		return t, ports.RunRecord{}, err
	}
	if t.Stop && !allowStop {
		return t, ports.RunRecord{}, record.Error(ports.ErrStopped)
	}
	if !taskBindingMatches(t.Summary.Task, b.Task) || t.active == nil || *t.active != b.RunID || !t.present {
		return t, ports.RunRecord{}, record.Error(ports.ErrBindingChanged)
	}
	r, err := s.run(ctx, tx, t, b.RunID)
	if err != nil {
		return t, r, err
	}
	if !allowStop && r.Preparation != nil && r.Preparation.RetryPending {
		return t, r, record.Error(ports.ErrBusy)
	}
	if r.State != ports.RunRunning || r.Executor == nil || r.Executor.PID != os.Getpid() || b.Owner == "" || r.Binding.Owner != b.Owner {
		return t, r, record.Error(ports.ErrBindingChanged)
	}
	if s.inspector != nil {
		identity, e := s.inspector.Identify(ctx, r.Executor.PID)
		if e != nil {
			return t, r, e
		}
		if identity != *r.Executor {
			return t, r, record.Error(ports.ErrBindingChanged)
		}
	}
	return t, r, nil
}

func (s *Local) RecordChild(ctx context.Context, b ports.RunBinding, identity *ports.ProcessIdentity) error {
	return s.recordChild(ctx, b, identity, nil)
}

func (s *Local) recordChild(ctx context.Context, b ports.RunBinding, identity *ports.ProcessIdentity, receipt func(*sql.Tx, ports.RunRecord) error) error {
	var pid, birth any
	if identity != nil {
		if identity.PID < 1 || identity.Birth == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		pid, birth = identity.PID, identity.Birth
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, r, e := s.owned(ctx, tx, b, identity == nil)
		if e != nil {
			return e
		}
		if identity != nil && r.Child != nil && *identity != *r.Child {
			return record.Error(ports.ErrBusy)
		}
		if e = s.verificationChild(ctx, tx, r, identity); e != nil {
			return e
		}
		if receipt != nil {
			if e = receipt(tx, r); e != nil {
				return e
			}
		}
		if e = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE runs SET child_pid=?,child_pid_identity=? WHERE id=? AND phase='running'", pid, birth, b.RunID); e != nil {
			return e
		}
		if dispatch := ports.WorkerPickup(ctx); identity != nil && r.Child == nil && dispatch > 0 {
			_, err := s.event(ctx, tx, b.Task.ID, &b.RunID, "worker_process_observed",
				map[string]any{"attempt": b.Attempt, "dispatch_id": dispatch})
			return err
		}
		return nil
	})
}

func (s *Local) SaveProgress(ctx context.Context, p ports.RunProgress) error {
	if len(p.Stage) != 0 && !json.Valid(p.Stage) {
		return record.Error(ports.ErrInvalidJSON)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, run, e := s.owned(ctx, tx, p.Run, false)
		if e != nil {
			return e
		}
		if p.Event != nil {
			switch p.Event.Kind {
			case ports.WorkerProtocolActivityEvent:
				if len(p.Stage) != 0 || !record.Equal(run.Binding.OwnerEpoch, p.Run.OwnerEpoch) {
					return record.Error(ports.ErrInvalidEvidence)
				}
				return s.saveWorkerActivity(ctx, tx, p.Run, p.Event.Detail)
			case "retry_predecessor", "retry_replacement", "retry_failure_delivery", followThroughEvent:
				return record.Error(ports.ErrInvalidEvidence)
			}
			if _, e = s.event(ctx, tx, p.Run.Task.ID, &p.Run.RunID, p.Event.Kind, p.Event.Detail); e != nil {
				return e
			}
		}
		if len(p.Stage) == 0 {
			return nil
		}
		// Store the run that wrote the task-level stage. Older executors
		// can leave the preceding run's stage in place when preparing a run.
		var stage record.Object
		if json.Unmarshal(p.Stage, &stage) == nil && stage != nil {
			stage["run_id"], _ = json.Marshal(p.Run.RunID)
			p.Stage, _ = json.Marshal(stage)
		}
		if t.Origin.Kind == "cluster" || t.Origin.Kind == "child_task" {
			stage := boardStage(p.Stage)
			changed := stage != "" && (t.stage == nil || stage != boardStage(record.Document(*t.stage)))
			if stage != "" && !changed {
				if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM events
					WHERE task_id=? AND run_id=? AND kind='execution_stage_changed')`, p.Run.Task.ID, p.Run.RunID).Scan(&changed); err != nil {
					return err
				}
			}
			if changed {
				if _, err := s.event(ctx, tx, p.Run.Task.ID, &p.Run.RunID, "execution_stage_changed",
					map[string]string{"stage": stage}); err != nil {
					return err
				}
			}
		}
		if e := affectedRow(tx, ctx, ports.ErrBusy, "UPDATE tasks SET stage_json=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?",
			string(p.Stage), record.Now(), p.Run.Task.ID, t.Revision); e != nil {
			return e
		}
		return s.saveBoardPhase(ctx, tx, p.Run.Task.ID, true)
	})
}
