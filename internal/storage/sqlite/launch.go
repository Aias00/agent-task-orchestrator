package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.RunLaunchTx = (*Local)(nil)
var _ ports.RunRequestLookup = (*Local)(nil)

type runRequest struct {
	Principal ports.PrincipalID `json:"principal"`
	Key       ports.SHA256      `json:"key_sha256"`
	Operation ports.Operation   `json:"operation"`
	Digest    ports.SHA256      `json:"args_sha256"`
}

func requestBinding(task ports.TaskID, req *ports.RequestIntent) (*runRequest, error) {
	if req == nil {
		return nil, nil
	}
	if req.Caller.Authority != ports.LocalAuthority || req.Caller.Principal == "" || req.Key == "" || !contract.ValidSHA(req.Digest) ||
		req.TaskID == nil || *req.TaskID != task || (req.Operation != ports.OpSubmit && req.Operation != ports.OpResume) {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	return &runRequest{req.Caller.Principal, record.Digest([]byte(req.Key)), req.Operation, req.Digest}, nil
}

func preparedRequest(ctx context.Context, tx *sql.Tx, task ports.TaskID, req *runRequest) (ports.RunID, error) {
	var run ports.RunID
	var id ports.TaskID
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT task_id,run_id,detail_json FROM events WHERE kind='run_request_prepared'
		AND json_extract(detail_json,'$.principal')=? AND json_extract(detail_json,'$.key_sha256')=? ORDER BY id LIMIT 1`,
		req.Principal, req.Key).Scan(&id, &run, &raw)
	if err != nil {
		return "", err
	}
	b, err := record.Decode[runRequest](raw)
	if err == nil && (id != task || b != *req) {
		err = record.Error(ports.ErrRequestConflict)
	}
	return run, err
}

func (s *Local) PreparedRequestRun(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent) (out ports.RunRecord, err error) {
	req, err := requestBinding(b.ID, &i)
	if err != nil {
		return out, err
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, b.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, b) {
			return record.Error(ports.ErrBindingChanged)
		}
		id, e := preparedRequest(ctx, tx, b.ID, req)
		if errors.Is(e, sql.ErrNoRows) {
			return record.Error(ports.ErrRequestUnresolved)
		}
		if e != nil {
			return e
		}
		out, e = s.run(ctx, tx, t, id)
		return e
	})
	return out, err
}

type storedLaunch struct {
	Token    ports.SHA256          `json:"launch_intent"`
	Spec     ports.SHA256          `json:"spec_sha256"`
	Launcher ports.ProcessIdentity `json:"launcher"`
	Owner    ports.OwnerID         `json:"owner"`
	Epoch    *ports.Epoch          `json:"owner_epoch"`
	Request  *runRequest           `json:"request"`
}

func readLaunch(ctx context.Context, tx *sql.Tx, r ports.RunRecord) (*storedLaunch, ports.LaunchReceipt, bool, error) {
	var receipt ports.LaunchReceipt
	var raw string
	b := r.Binding
	err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_launch_reserved' ORDER BY id DESC LIMIT 1`,
		b.Task.ID, b.RunID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, receipt, false, nil
	}
	if err != nil {
		return nil, receipt, false, err
	}
	i, err := record.Decode[storedLaunch](raw)
	if err != nil {
		return nil, receipt, false, err
	}
	var claimed bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='runtime_run_owner')`,
		b.Task.ID, b.RunID).Scan(&claimed); err != nil {
		return nil, receipt, false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_launch_settled' ORDER BY id DESC LIMIT 1`,
		b.Task.ID, b.RunID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return &i, receipt, claimed, nil
	}
	if err == nil {
		receipt, err = record.Decode[ports.LaunchReceipt](raw)
	}
	return &i, receipt, claimed, err
}

func launchEvidence(i ports.LaunchIntent) (storedLaunch, error) {
	request, err := requestBinding(i.Run.Task.ID, i.Request)
	return storedLaunch{i.Token, i.Spec, i.Launcher, i.Run.Owner, i.Run.OwnerEpoch, request}, err
}

func (s *Local) ReserveRunLaunch(ctx context.Context, i ports.LaunchIntent) error {
	anchor, err := launchEvidence(i)
	if err != nil {
		return err
	}
	if !contract.ValidSHA(i.Token) || i.Launcher.PID != os.Getpid() || i.Launcher.Birth == "" || s.inspector == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, i.Run.Task.ID)
		if e != nil {
			return e
		}
		if t.Stop || t.active == nil || *t.active != i.Run.RunID || !taskBindingMatches(t.Summary.Task, i.Run.Task) || t.Spec.Digest != i.Spec {
			return record.Error(ports.ErrBindingChanged)
		}
		r, e := s.run(ctx, tx, t, i.Run.RunID)
		if e != nil {
			return e
		}
		if r.State != ports.RunLaunching || r.Preparation == nil || r.Executor != nil || r.Launch != nil || r.Binding.Owner != i.Run.Owner ||
			!record.Equal(r.Binding.OwnerEpoch, i.Run.OwnerEpoch) {
			return record.Error(ports.ErrRequestConflict)
		}
		var raw string
		e = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_request_prepared' ORDER BY id DESC LIMIT 1`,
			i.Run.Task.ID, i.Run.RunID).Scan(&raw)
		switch {
		case e == nil:
			bound, err := record.Decode[runRequest](raw)
			if err != nil {
				return err
			}
			if !record.Equal(anchor.Request, &bound) {
				return record.Error(ports.ErrRequestConflict)
			}
		case !errors.Is(e, sql.ErrNoRows):
			return e
		case anchor.Request != nil:
			return record.Error(ports.ErrRequestConflict)
		}
		actual, e := s.inspector.Identify(ctx, i.Launcher.PID)
		if e != nil || actual != i.Launcher {
			return record.Error(ports.ErrInvalidEvidence)
		}
		_, e = s.event(ctx, tx, t.Summary.Task.ID, &i.Run.RunID, "run_launch_reserved", anchor)
		return e
	})
}

func (s *Local) SettleRunLaunch(ctx context.Context, set ports.LaunchSettlement) (out ports.LaunchReceipt, err error) {
	i := set.Intent
	anchor, err := launchEvidence(i)
	if err != nil {
		return out, err
	}
	if set.State != ports.EffectNotIssued && set.State != ports.EffectUnknown {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		b := i.Run
		t, e := s.task(ctx, tx, b.Task.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, b.Task) || t.active == nil || *t.active != b.RunID || t.Spec.Digest != i.Spec {
			return record.Error(ports.ErrBindingChanged)
		}
		r, e := s.run(ctx, tx, t, b.RunID)
		if e != nil {
			return e
		}
		saved, prior, claimed, e := readLaunch(ctx, tx, r)
		if e != nil {
			return e
		}
		if saved == nil || saved.Token != anchor.Token || saved.Spec != anchor.Spec || saved.Owner != anchor.Owner ||
			saved.Launcher != anchor.Launcher || !record.Equal(saved.Epoch, anchor.Epoch) ||
			(anchor.Request != nil && !record.Equal(saved.Request, anchor.Request)) {
			return record.Error(ports.ErrBindingChanged)
		}
		if claimed {
			return record.Error(ports.ErrBusy)
		}
		if prior.State != "" {
			if prior.State != set.State || (set.Process != nil && !record.Equal(prior.Process, set.Process)) {
				return record.Error(ports.ErrRequestConflict)
			}
			out = prior
			return nil
		}
		if r.State == ports.RunSettled || r.Child != nil || s.inspector == nil {
			return record.Error(ports.ErrBusy)
		}
		current, identifyErr := s.inspector.Identify(ctx, os.Getpid())
		launcher := identifyErr == nil && current == i.Launcher
		if set.State == ports.EffectNotIssued {
			if !launcher || r.Executor != nil || set.Process != nil {
				return record.Error(ports.ErrInvalidEvidence)
			}
		} else if !launcher {
			// A foreign caller needs exit evidence for the launch authority
			// or the exact, registered executor before revoking the gate.
			if e = witnessedExit(ctx, s.inspector, i.Launcher, 0); e != nil {
				if r.Executor == nil || !record.Equal(r.Executor, set.Process) {
					return e
				}
				if e = witnessedExit(ctx, s.inspector, *r.Executor, r.Executor.PID); e != nil {
					return e
				}
			}
		}
		if r.Executor != nil && set.Process != nil && *r.Executor != *set.Process {
			return record.Error(ports.ErrBindingChanged)
		}
		process := r.Executor
		if process == nil {
			process = set.Process
		}
		var pid, birth any
		if process != nil {
			if process.PID < 1 || process.Birth == "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			pid, birth = process.PID, process.Birth
		}
		code, outcome, state := ports.ErrLaunchFailed, "failed", "blocked"
		if set.State == ports.EffectUnknown {
			code, outcome = ports.ErrExecutionUnknown, "blocked"
		} else if t.Stop {
			state = "stopped"
		}
		now := record.Now()
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE runs SET phase='settled',outcome=?,error_code=?,settled_at=?,pid=?,pid_identity=?
			WHERE id=? AND task_id=? AND phase IN ('launching','running')`, outcome, code, now, pid, birth, b.RunID, b.Task.ID); e != nil {
			return e
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status=?,reason=?,revision=revision+1,updated_at=?
			WHERE id=? AND active_run_id=? AND revision=?`, state, code, now, b.Task.ID, b.RunID, t.Revision); e != nil {
			return e
		}
		out = ports.LaunchReceipt{State: set.State, Process: process, Reason: &code}
		_, e = s.event(ctx, tx, b.Task.ID, &b.RunID, "run_launch_settled", out)
		return e
	})
	if err != nil {
		return ports.LaunchReceipt{}, err
	}
	return out, nil
}
