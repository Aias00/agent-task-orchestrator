package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Controller) controllerBudget(tx controllerTx) budget.BudgetQuery {
	q := BudgetQuery(tx.ctx, tx.Tx)
	q.Cluster = s.Cluster
	return q
}

func (s *Controller) SuccessorBudgets() ports.BudgetAuthority {
	return budget.BudgetLedger{Run: func(ctx context.Context, write bool, action func(budget.BudgetQuery) error) error {
		if f, ok := ctx.Value(launchBudgetKey{}).(*launchBudgetFence); ok && f.db == s.db {
			if err := action(s.controllerBudget(controllerTx{f.tx, ctx, s.policy().document})); err != nil {
				return mapError(err)
			}
			if !write {
				return nil
			}
			if err := contract.CheckWritePolicy(ctx); err != nil {
				return err
			}
			if err := f.tx.Commit(); err != nil {
				return mapError(err)
			}
			return f.acquire(ctx)
		}
		return s.transaction(ctx, write, func(tx controllerTx) error { return action(s.controllerBudget(tx)) })
	}}
}

func (s *Controller) SuccessorInvocation(ctx context.Context, r ports.BudgetRun) (identity task.SuccessorIdentity, seal task.TakeoverSeal, err error) {
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		q := s.controllerBudget(tx)
		if _, e := q.LiveBudget(r); e != nil {
			return e
		}
		loc := r.Head.Location
		var e error
		identity, e = q.PredecessorIdentity(loc)
		if e != nil {
			return e
		}
		seal, _, e = q.PredecessorSeal(loc)
		return e
	})
	return
}

// Version 2 controllers create the optional ledger atomically on first transfer.
// Preview and ordinary reads never install tables or import execution history.
func (tx controllerTx) hasLedger() (bool, error) {
	var ok bool
	err := tx.QueryRowContext(tx.ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='budget_member')").Scan(&ok)
	return ok, err
}

// The transfer contract is the permanent fence, including after the new
// execution settles. Do not maintain a second mutable task-state flag.
func (tx controllerTx) activeStandalone(id ports.TaskID) error {
	if ok, e := tx.hasLedger(); e != nil || !ok {
		return e
	}
	var advanced bool
	if err := tx.QueryRowContext(tx.ctx, `SELECT EXISTS(SELECT 1 FROM budget_member m
 JOIN budget_contract c ON c.source_binding=m.binding_key
 WHERE m.task_id=? AND m.parent_id='')`, id).Scan(&advanced); err != nil {
		return err
	}
	if advanced {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Controller) SuccessorHead(ctx context.Context, b ports.TaskBinding) (snap *ports.BudgetSnapshot, prior task.SuccessorIdentity, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		if ok, e := tx.hasLedger(); e != nil || !ok {
			return e
		}
		var raw string
		e := tx.QueryRowContext(ctx, "SELECT location FROM budget_member WHERE task_id=? AND parent_id=''", b.ID).Scan(&raw)
		if e == sql.ErrNoRows {
			return nil
		}
		if e != nil {
			return e
		}
		loc, e := record.Decode[ports.ExecutionLocation](raw)
		if e != nil {
			return e
		}
		want, e := task.ExecutionLocation(b, loc.Site.Instance)
		if e != nil || loc != want {
			return record.Error(ports.ErrBindingChanged)
		}
		q := s.controllerBudget(tx)
		snap, e = q.IdleHead(loc)
		if e != nil {
			return e
		}
		prior, e = q.PredecessorIdentity(loc)
		return e
	})
	return
}

func (s *Controller) SuccessorCursor(ctx context.Context, b ports.TaskBinding) (out ports.SHA256, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		t, e := s.task(tx, b.ID)
		if e != nil {
			return e
		}
		out, e = s.successorCursor(tx, t, b)
		return e
	})
	return
}

func (s *Controller) successorCursor(tx controllerTx, t controlTask, b ports.TaskBinding) (ports.SHA256, error) {
	if s.embedded == "" || t.Placement.Node.Node != s.embedded {
		return "", record.Error(ports.ErrUnsupportedCapability)
	}
	if b.Kind != ports.StandaloneTask || !reflect.DeepEqual(t.Task, b) {
		return "", record.Error(ports.ErrBindingChanged)
	}
	if err := tx.activeStandalone(b.ID); err != nil {
		return "", err
	}
	var snap record.ClusterObservation
	if t.Status != "blocked" && t.Status != "stopped" || t.Placement.Reserved || t.PublishRun != nil || t.Lease != nil || json.Unmarshal(t.snapshot(), &snap) != nil || snap.Execution.Run == nil || snap.Execution.State != "idle" || !snap.Execution.Verified {
		return "", record.Error(ports.ErrNotResumable)
	}
	if p, e := tx.pending(b.ID); e != nil {
		return "", e
	} else if p != nil {
		return "", record.Error(ports.ErrBusy)
	}
	var seq int64
	if err := tx.QueryRowContext(tx.ctx, "SELECT COALESCE(max(seq),0) FROM commands WHERE task=?", b.ID).Scan(&seq); err != nil {
		return "", err
	}
	input, err := s.inputVersion(tx, b.ID)
	if err != nil {
		return "", err
	}
	return task.EvidenceDigest("successor_cursor/v1", []any{b, t.Version, t.Spec.Digest, t.Status, t.Desired, snap, seq, input})
}

func (s *Controller) ClusterSuccessorReceipt(ctx context.Context, c ports.Caller, key ports.RequestKey) (out task.ClusterSuccessorReceipt, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		var raw []byte
		var digest ports.SHA256
		e := tx.QueryRowContext(ctx, "SELECT digest,data FROM receipts WHERE principal=? AND operation='successor_create' AND key=?", c.Principal, key).Scan(&digest, &raw)
		if e == sql.ErrNoRows {
			return record.Error(ports.ErrNotFound)
		}
		if e != nil {
			return e
		}
		if json.Unmarshal(raw, &out) != nil || out.Digest != digest || out.Command == "" || out.Target == "" {
			return record.Error(ports.ErrStateCorrupt)
		}
		return nil
	})
	return
}

// CommitStandaloneSuccessor holds the original task row across the final
// comparison, ledger movement, target reservation, command and replay receipt.
// No node RPC or process launch is attempted inside the transaction.
func (s *Controller) CommitStandaloneSuccessor(ctx context.Context, x task.ClusterTransfer) (task.ClusterSuccessorReceipt, error) {
	var out task.ClusterSuccessorReceipt
	i, req := x.Request, x.Frozen
	b := req.Old.Summary.Task
	if i.Operation != "successor_create" || i.Caller.Authority != ports.ClusterAuthority || i.Caller.Principal != "@local" || i.Caller.Origin != ports.OriginCLI || i.Caller.Principal != req.Witness.IdentityArchive().Operator ||
		i.TaskID == nil || *i.TaskID != b.ID || !contract.ValidSHA(i.Digest) || !contract.ValidRequestKey(string(i.Key)) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err := s.transaction(ctx, true, func(tx controllerTx) error {
		doc, err := tx.request(i)
		if err != nil {
			return err
		}
		if doc != nil {
			if json.Unmarshal(doc, &out) != nil || out.Source != b.ID || out.Digest != i.Digest || out.Intent != req.Intent {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		if err = tx.requireAdmission(); err != nil {
			return err
		}
		t, err := s.task(tx, b.ID)
		if err != nil {
			return err
		}
		cursor, err := s.successorCursor(tx, t, b)
		if err != nil {
			return err
		}
		var src task.TakeoverSource
		var observed record.ClusterObservation
		if cursor != x.Cursor || t.Spec.Digest != req.Old.Spec.Digest || json.Unmarshal(req.Current.Document, &src) != nil ||
			json.Unmarshal(t.snapshot(), &observed) != nil || observed.Execution.Run == nil || *observed.Execution.Run != src.Evidence.Binding.Run ||
			src.Evidence.Location != x.Head.Location || src.Evidence.State != t.Status {
			return record.Error(ports.ErrStaleRequest)
		}
		input, err := s.inputVersion(tx, b.ID)
		if err != nil {
			return err
		}
		if src.Evidence.Binding.InputRevision == nil || *src.Evidence.Binding.InputRevision != input.Revision || input.Digest != src.Evidence.Binding.InputDigest {
			return record.Error(ports.ErrInputPending)
		}

		target, err := record.ID("task")
		if err != nil {
			return err
		}
		run, err := record.ID("run")
		if err != nil {
			return err
		}
		f := ports.ClusterTask{Task: ports.TaskBinding{ID: ports.TaskID(target), Repository: t.Task.Repository, Node: t.Task.Node}, Placement: t.Placement, Spec: req.Witness.Contract.Spec, RawSpec: req.Witness.Contract.Spec.Document}
		f.Placement.LocalTaskID = ports.TaskID(target)
		next, err := s.submit(tx, ports.ClusterAdmission{Request: i, Kind: ports.CommandSubmit, Frozen: &f})
		if err != nil {
			return err
		}
		next.Successor = true
		rows, err := s.inputs(tx, b.ID)
		if err != nil {
			return err
		}
		if err = record.InheritInputs(s.Codec, rows, b.ID, next.Task.ID, func(in ports.InputRecord) error {
			doc, err := record.EncodeInput(in)
			if err != nil {
				return err
			}
			err = tx.exec("INSERT INTO task_inputs(task,revision,record) VALUES(?,?,?)", in.TaskID, in.Revision, doc)
			return err
		}); err != nil {
			return err
		}
		loc, err := task.ExecutionLocation(next.Task, x.Head.Location.Site.Instance)
		if err != nil {
			return err
		}
		head := ports.BudgetHead{Location: loc, Fence: x.Head.Fence + 1, Contract: f.Spec.Digest}
		submit := task.SuccessorSubmit{Head: head, Run: ports.RunID(run), Intent: req.Intent, Reviewer: req.Witness.Contract.Reviewer}
		payload, err := s.canonical(submit)
		if err != nil {
			return err
		}
		cmd, err := s.queue(tx, next, ports.CommandSubmit, i.Caller.Principal, payload)
		if err != nil {
			return err
		}
		if err = tx.exec(budget.SuccessorBudgetDDL); err != nil {
			return err
		}
		q := s.controllerBudget(tx)
		if x.Seed != nil {
			if x.Seed.Source != x.Head {
				return record.Error(ports.ErrBindingChanged)
			}
			snap, err := q.SeedBudget(*x.Seed)
			if err != nil {
				return err
			}
			if snap.Head != x.Head || snap.Cursor != src.Evidence.Version.Budget || snap.Version != req.ExpectedVersion {
				return record.Error(ports.ErrStaleRequest)
			}
		}
		req.Transfer = ports.BudgetEvent{Run: ports.BudgetRun{Head: x.Head}, Step: ports.BudgetAdvance, Receipt: ports.EventID(cmd.Sequence), Next: &head}
		if submit.Reviewer != nil {
			req.Transfer.NextReviewer = submit.Reviewer.Digest
		}
		req.Transfer.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{req.Intent, req.Current.Digest, req.Witness.Digest, req.Witness.Contract.DiffSHA, &head, req.ExpectedVersion})
		if err != nil {
			return err
		}
		d, err := q.FreezeTransfer(req)
		if err != nil {
			return err
		}
		t.Version++
		if err = tx.save(t); err != nil {
			return err
		}
		if err = tx.save(next); err != nil {
			return err
		}
		out = task.ClusterSuccessorReceipt{Intent: req.Intent, Digest: i.Digest, Source: b.ID, Target: next.Task.ID, Run: submit.Run, Command: cmd.ID, Group: d.Group, Version: d.Version, Seal: req.Current.Digest, Diff: req.Witness.Contract.DiffSHA}
		result, err := record.JSON(out)
		if err != nil {
			return err
		}
		if err = tx.saveRequest(i, result); err != nil {
			return err
		}
		return tx.bindIngress(next.Task, &cmd.ID)
	})
	if err != nil {
		return task.ClusterSuccessorReceipt{}, err
	}
	return out, nil
}
