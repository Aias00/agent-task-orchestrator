package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.CheckExecutionTx = (*Local)(nil)

type checkExecutionStart struct {
	ID       string                `json:"check_id"`
	Dispatch ports.EventID         `json:"dispatch_id"`
	Manifest ports.SHA256          `json:"manifest_sha256"`
	Class    string                `json:"execution_class"`
	Executor ports.ProcessIdentity `json:"executor"`
}

func (s *Local) StartCheckExecution(ctx context.Context, req ports.CheckRequest, manifest ports.SHA256) error {
	b := req.Binding
	if req.Dispatch == nil || req.Dispatch.TaskID != b.Task.ID || !record.Equal(req.Dispatch.RunID, &b.RunID) ||
		req.Dispatch.SourceInstance != s.instance || !contract.ValidSHA(manifest) {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, run, err := s.owned(ctx, tx, b, false)
		if err != nil {
			return err
		}
		ref, raw, open, err := s.latestVerification(ctx, tx, b)
		if err != nil {
			return err
		}
		dispatch, err := record.Decode[checkDispatch](raw)
		if err != nil || !open || ref.ID != req.Dispatch.ID || dispatch.Source != "checks" ||
			dispatch.Attempt != b.Attempt || dispatch.Owner != b.Owner || !record.Equal(dispatch.Epoch, b.OwnerEpoch) ||
			!record.Equal(dispatch.Product, req.Snapshot) || dispatch.Input != req.Inputs.Digest ||
			!record.Equal(dispatch.Revision, &req.Inputs.Revision) || !sameCheckEvent(dispatch.Snapshot, req.Inputs.Ref) ||
			!record.Equal(run.Binding.OwnerEpoch, b.OwnerEpoch) || run.Executor.Birth == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		binding := dispatch.Binding
		if binding == nil || t.Worktree == nil || req.Worktree.Path != t.Worktree.Path ||
			binding.CWD != record.Digest([]byte(req.Worktree.Path)) || dispatch.Base != req.Worktree.Base ||
			binding.Source != s.instance || binding.Spec != t.Spec.Digest ||
			!record.Equal(binding.Generation, b.Task.Generation) || !record.Equal(binding.ControlEpoch, b.Task.ControlEpoch) ||
			!record.Equal(binding.Node, b.Task.Node) {
			return record.Error(ports.ErrBindingChanged)
		}
		var started bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind=?
			AND json_extract(detail_json,'$.dispatch_id')=?)`, b.Task.ID, b.RunID, ports.CheckExecutionStartedEvent, ref.ID).Scan(&started); err != nil {
			return err
		}
		if started {
			return record.Error(ports.ErrExecutionUnknown)
		}
		id, err := record.ID("check")
		if err != nil {
			return err
		}
		class := "implementation_host_checks"
		if run.Kind == ports.RunRecheck {
			class = "recheck_host_checks"
		} else if b.Task.Kind == ports.FinalTask || run.Preparation != nil && run.Preparation.VerificationOnly {
			class = "final_host_checks"
		}
		_, err = s.event(ctx, tx, b.Task.ID, &b.RunID, ports.CheckExecutionStartedEvent,
			checkExecutionStart{ID: id, Dispatch: ref.ID, Manifest: manifest, Class: class, Executor: *run.Executor})
		return err
	})
}

// ReadCheckExecution reads the claim and terminal event in one snapshot.
// If the executor is no longer live, it checks once for a terminal commit
// that could have landed after that snapshot. An exact ID can locate history.
// Discovery only observes the active run.
func (s *Local) ReadCheckExecution(ctx context.Context, task ports.TaskID, active *ports.RunID, id string) (out ports.CheckExecution, err error) {
	out = ports.CheckExecution{Task: task, State: "unregistered"}
	var start checkExecutionStart
	var liveOwner bool
	err = s.read(ctx, func(tx *sql.Tx) error {
		var opened, started string
		e := tx.QueryRowContext(ctx, `SELECT started.run_id,started.detail_json,opened.detail_json
			FROM events started JOIN events opened ON opened.id=json_extract(started.detail_json,'$.dispatch_id')
			AND opened.task_id=started.task_id AND opened.run_id=started.run_id AND opened.kind='verification_dispatch_open'
			WHERE started.task_id=? AND started.kind=? AND
			((?='' AND started.run_id=?) OR (?<>'' AND json_extract(started.detail_json,'$.check_id')=?))
			ORDER BY started.id DESC LIMIT 1`, task, ports.CheckExecutionStartedEvent, id, active, id, id).
			Scan(&out.Run, &started, &opened)
		if errors.Is(e, sql.ErrNoRows) {
			if id != "" {
				return record.Error(ports.ErrNotFound)
			}
			return nil
		}
		if e != nil {
			return e
		}
		start, e = record.Decode[checkExecutionStart](started)
		if e != nil {
			return e
		}
		dispatch, e := record.Decode[checkDispatch](opened)
		if e != nil || dispatch.Binding == nil || dispatch.Source != "checks" || dispatch.Binding.Source != s.instance ||
			!contract.ValidID(start.ID, "check") || !contract.ValidSHA(start.Manifest) {
			return record.Error(ports.ErrStateCorrupt)
		}
		out.ID, out.Class, out.Dispatch, out.Source = start.ID, start.Class, start.Dispatch, s.instance
		out.Attempt, out.Generation = dispatch.Attempt, dispatch.Binding.Generation
		out.Product, out.Input, out.InputDigest = dispatch.Product, dispatch.Revision, dispatch.Input
		out.State = "unknown"
		if e := readCheckTerminal(ctx, tx, &out); e != nil || out.State != "unknown" {
			return e
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN tasks t ON t.active_run_id=r.id AND t.id=r.task_id
			WHERE r.task_id=? AND r.id=? AND r.phase='running' AND r.pid=? AND r.pid_identity=?)`,
			task, out.Run, start.Executor.PID, start.Executor.Birth).Scan(&liveOwner)
	})
	if err == nil && out.State == "unknown" && liveOwner && s.inspector != nil {
		obs, e := s.inspector.Inspect(ctx, start.Executor)
		if e == nil && obs.Identity == start.Executor && obs.Disposition == ports.ProcessLive {
			out.State = "running"
		} else {
			err = s.read(ctx, func(tx *sql.Tx) error {
				return readCheckTerminal(ctx, tx, &out)
			})
		}
	}
	return
}

// ReadCheckProgress only joins host registrations to receipts in the same run.
func (s *Local) ReadCheckProgress(ctx context.Context, task ports.TaskID, run ports.RunID) (ports.CheckProgress, error) {
	var out ports.CheckProgress
	latest, err := s.ReadCheckExecution(ctx, task, &run, "")
	if err != nil || latest.ID == "" {
		return out, err
	}
	if latest.Result != nil {
		out.LastSettled = &latest
		return out, nil
	}
	out.Current = &latest
	var id string
	err = s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT json_extract(started.detail_json,'$.check_id')
			FROM events finished JOIN events started ON started.task_id=finished.task_id AND started.run_id=finished.run_id
				AND started.kind=? AND json_extract(started.detail_json,'$.dispatch_id')=json_extract(finished.detail_json,'$.dispatch_id')
			WHERE finished.task_id=? AND finished.run_id=? AND finished.kind='checks_finished'
				AND finished.id<? ORDER BY finished.id DESC LIMIT 1`, ports.CheckExecutionStartedEvent, task, run, latest.Dispatch).Scan(&id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	prior, err := s.ReadCheckExecution(ctx, task, &run, id)
	if err == nil && prior.Result != nil && prior.Attempt < latest.Attempt && prior.Run == run {
		out.LastSettled = &prior
	}
	return out, err
}

func readCheckTerminal(ctx context.Context, tx *sql.Tx, out *ports.CheckExecution) error {
	var event ports.EventID
	var kind, raw string
	e := tx.QueryRowContext(ctx, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id=? AND id>?
		AND ((kind IN ('checks_finished','verification_dispatch_resolved') AND json_extract(detail_json,'$.dispatch_id')=?)
			OR (kind='verification_dispatch_resolved' AND json_extract(detail_json,'$.reconciled_event_id')=?))
		ORDER BY CASE WHEN kind='checks_finished' THEN 0 ELSE 1 END,id DESC LIMIT 1`,
		out.Task, out.Run, out.Dispatch, out.Dispatch, out.Dispatch).Scan(&event, &kind, &raw)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	doc, e := record.Decode[record.Object](raw)
	if e != nil {
		return e
	}
	if kind == "checks_finished" {
		passed := record.Get[*bool](doc, "passed")
		if passed == nil || record.Get[ports.Attempt](doc, "attempt") != out.Attempt ||
			!record.Equal(record.Get[*ports.ProductID](doc, "product_id"), out.Product) ||
			record.Get[ports.SHA256](doc, "input_sha256") != out.InputDigest ||
			!record.Equal(record.Get[*ports.Revision](doc, "input_revision"), out.Input) {
			return record.Error(ports.ErrStateCorrupt)
		}
		type receiptSummary struct {
			id, criterion string
			diagnostic    string
		}
		receipts, e := readRows(ctx, tx, func(row scanner) (receiptSummary, error) {
			var r receiptSummary
			err := row.Scan(&r.id, &r.criterion, &r.diagnostic)
			return r, err
		}, `SELECT receipt_id,criterion_id,COALESCE(diagnostic_json,'null') FROM checks WHERE task_id=? AND run_id=? AND attempt=?
			AND id IN (SELECT value FROM json_each(?, '$.check_row_ids')) ORDER BY id`, out.Task, out.Run, out.Attempt, raw)
		if e != nil {
			return e
		}
		if len(receipts) != len(record.Get[[]int64](doc, "check_row_ids")) {
			return record.Error(ports.ErrStateCorrupt)
		}
		result := &ports.CheckExecutionResult{Event: event, Passed: *passed,
			Failure: record.Get[*ports.ErrorCode](doc, "failure"), Failed: record.Get[[]string](doc, "failed_criteria")}
		for _, row := range receipts {
			result.ReceiptIDs = append(result.ReceiptIDs, row.id)
			if len(result.Diagnostics) >= 20 || !contract.ValidToken(row.criterion) {
				continue
			}
			var diagnostic *ports.CheckExecutionDiagnostic
			if json.Unmarshal([]byte(row.diagnostic), &diagnostic) != nil || diagnostic == nil ||
				diagnostic.Command < 1 || !contract.ValidToken(string(diagnostic.Code)) {
				continue
			}
			diagnostic.Criterion = row.criterion
			result.Diagnostics = append(result.Diagnostics, *diagnostic)
		}
		out.State, out.Result = "finished", result
	} else if record.Get[ports.EventID](doc, "reconciled_event_id") == out.Dispatch {
		out.State = "operator_reconciled"
	} else if record.Get[ports.ErrorCode](doc, "exit_reason") == ports.ErrStopped {
		out.State = "stopped"
	} else {
		out.State = "interrupted"
	}
	return nil
}
