package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Replay an unimported history in a disposable database. Preview never takes
// a writer lock on the live database or makes the old task a ledger member.
func PreviewBudget(ctx context.Context, h ports.BudgetHistory) (ports.BudgetSnapshot, error) {
	var zero ports.BudgetSnapshot
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return zero, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, budget.SuccessorBudgetDDL); err != nil {
		return zero, err
	}
	q := BudgetQuery(ctx, tx)
	loc := h.Source.Location
	if loc.Site.Authority == ports.ClusterAuthority {
		q.Cluster = loc.Site.Node.Cluster
	} else {
		workflow := loc.Key.Parent != ""
		q.Workflow = &workflow
		q.Instance = loc.Site.Instance
	}
	return q.SeedBudget(h)
}

type SuccessorRead struct {
	TakeoverRead
	Budget ports.BudgetSnapshot
	Prior  task.SuccessorIdentity
}

func (s *Local) ReadStandaloneSuccessor(ctx context.Context, target ports.TaskBinding) (out SuccessorRead, err error) {
	if target.Kind != ports.StandaloneTask || target.Node != nil || target.ParentID != nil {
		return out, record.Error(ports.ErrBindingChanged)
	}
	out.TakeoverRead, err = s.ReadTakeoverSource(ctx, target)
	if err != nil {
		return out, err
	}
	var history ports.BudgetHistory
	err = s.read(ctx, func(tx *sql.Tx) error {
		q := s.localBudget(ctx, tx)
		snapshot, e := q.LocalHead(target.ID)
		if e != nil {
			return e
		}
		if snapshot == nil {
			h := ports.BudgetHead{Location: out.Evidence.Location, Contract: out.Task.Spec.Digest, Fence: 1}
			history, e = s.budgetHistory(ctx, tx, h, out.Snapshot.Version)
			return e
		}
		out.Budget = *snapshot
		out.Prior, e = q.PredecessorIdentity(out.Evidence.Location)
		return e
	})
	if err != nil {
		return out, err
	}
	if history.Source.Fence != 0 {
		out.Budget, err = PreviewBudget(ctx, history)
		if err != nil {
			return out, err
		}
	}
	if out.Budget.Head.Contract != out.Task.Spec.Digest || out.Budget.Head.Location != out.Evidence.Location || out.Budget.Uncertain != 0 || out.Budget.Open != 0 {
		return out, record.Error(ports.ErrBindingChanged)
	}
	out.Evidence.Version.Budget = out.Budget.Cursor
	return out, nil
}

// SuccessorReceipt is immutable. Run progress is queried independently.
type SuccessorReceipt struct {
	Intent  ports.SHA256 `json:"intent_id"`
	Digest  ports.SHA256 `json:"request_sha256"`
	Source  ports.TaskID `json:"source"`
	Target  ports.TaskID `json:"successor"`
	Run     ports.RunID  `json:"run_id"`
	Group   ports.SHA256 `json:"budget_group_id"`
	Version int64        `json:"budget_version"`
	Seal    ports.SHA256 `json:"takeover_source_sha256"`
	Diff    ports.SHA256 `json:"diff_sha256"`
}

func (s *Local) SuccessorReceipt(ctx context.Context, target ports.TaskID, intent ports.SHA256) (out SuccessorReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var raw string
		e := tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE task_id=? AND kind='successor_created'", target).Scan(&raw)
		if errors.Is(e, sql.ErrNoRows) {
			return record.Error(ports.ErrNotFound)
		}
		if e != nil {
			return e
		}
		out, e = record.Decode[SuccessorReceipt](raw)
		if e != nil {
			return e
		}
		if out.Intent != intent || out.Target != target {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	})
	return
}

func (s *Local) CreateSuccessor(ctx context.Context, src SuccessorRead, creation ports.TaskCreation, req budget.FrozenTransfer, digest ports.SHA256) (SuccessorReceipt, error) {
	var out SuccessorReceipt
	old := src.Task.Summary.Task
	next := creation.Task.Summary.Task
	if creation.Run == nil || creation.RetryFrom != nil || creation.Followup != nil || old.Kind != ports.StandaloneTask || next.Kind != ports.StandaloneTask || old.Node != nil || next.Node != nil ||
		old.Repository != next.Repository || !reflect.DeepEqual(req.Old, src.Task) || !reflect.DeepEqual(creation.Task.Spec, req.Witness.Contract.Spec) || !reflect.DeepEqual(creation.Task.Reviewer, req.Witness.Contract.Reviewer) || !contract.ValidSHA(digest) || creation.Submitter.Principal != req.Witness.IdentityArchive().Operator {
		return out, record.Error(ports.ErrBindingChanged)
	}
	_, err := s.insertTask(ctx, creation, nil, func(tx *sql.Tx) error {
		current := TakeoverRead{Snapshot: src.Snapshot}
		if err := s.bindTakeoverRead(ctx, tx, old, old, src.Evidence.Location, &current); err != nil {
			return err
		}
		if err := s.VerifySuccessorExit(ctx, current); err != nil {
			return err
		}
		q := s.localBudget(ctx, tx)
		snap, err := q.LocalHead(old.ID)
		if err != nil {
			return err
		}
		if snap == nil {
			history, err := s.budgetHistory(ctx, tx, src.Budget.Head, src.Snapshot.Version)
			if err != nil {
				return err
			}
			seeded, err := q.SeedBudget(history)
			if err != nil {
				return err
			}
			snap = &seeded
		}
		current.Evidence.Version.Budget = snap.Cursor
		if !reflect.DeepEqual(current.Evidence, src.Evidence) || !reflect.DeepEqual(*snap, src.Budget) || !reflect.DeepEqual(current.Task, src.Task) {
			return record.Error(ports.ErrStaleRequest)
		}
		if err := s.inheritInputs(ctx, tx, old.ID, next.ID); err != nil {
			return err
		}
		ref, err := s.event(ctx, tx, old.ID, nil, "successor_committed", map[string]any{"intent_id": req.Intent, "superseded_by": next.ID, "source_sha256": req.Current.Digest})
		if err != nil {
			return err
		}
		loc, err := task.ExecutionLocation(next, s.instance)
		if err != nil {
			return err
		}
		head := ports.BudgetHead{Location: loc, Contract: creation.Task.Spec.Digest, Fence: snap.Head.Fence + 1}
		req.ExpectedVersion = snap.Version
		req.Transfer = ports.BudgetEvent{Step: ports.BudgetAdvance, Receipt: ref.ID, Run: ports.BudgetRun{Head: snap.Head}, Next: &head}
		if cfg := creation.Task.Reviewer; cfg != nil {
			req.Transfer.NextReviewer = cfg.Digest
		}
		req.Transfer.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{req.Intent, req.Current.Digest, req.Witness.Digest, req.Witness.Contract.DiffSHA, &head, snap.Version})
		if err != nil {
			return err
		}
		d, err := q.FreezeTransfer(req)
		if err != nil {
			return err
		}
		out = SuccessorReceipt{Intent: req.Intent, Digest: digest, Source: old.ID, Target: next.ID, Run: creation.Run.RunID, Group: d.Group, Version: d.Version, Seal: req.Current.Digest, Diff: req.Witness.Contract.DiffSHA}
		_, err = s.event(ctx, tx, next.ID, nil, "successor_created", out)
		return err
	})
	if err != nil {
		return SuccessorReceipt{}, err
	}
	return out, nil
}

// StandaloneGrant reads the immutable subject of a transfer and the current
// effective reviewer together. The transferred-from row need not be runnable.
func (s *Local) StandaloneGrant(ctx context.Context, run ports.BudgetRun) (prior task.SuccessorIdentity, current ports.TaskRecord, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		loc := run.Head.Location
		q := s.localBudget(ctx, tx)
		snap, e := q.LiveBudget(run)
		if e != nil {
			return e
		}
		if snap.Head != run.Head || loc.Site.Authority != ports.LocalAuthority || loc.Key.Parent != "" {
			return record.Error(ports.ErrBindingChanged)
		}
		row, e := s.task(ctx, tx, loc.Local)
		if e != nil {
			return e
		}
		if row.active == nil || *row.active != run.Run || row.Stop || row.Spec.Digest != run.Head.Contract {
			return record.Error(ports.ErrBindingChanged)
		}
		entry, e := s.run(ctx, tx, row, run.Run)
		if e != nil {
			return e
		}
		if entry.State != ports.RunRunning || entry.Stop || entry.Binding.Owner != run.Owner || entry.Preparation == nil || entry.Preparation.RetryAuthority == nil || entry.Preparation.RetryAuthority.Run != run {
			return record.Error(ports.ErrBindingChanged)
		}
		current = row.TaskRecord
		prior, e = q.PredecessorIdentity(loc)
		return e
	})
	return
}

// SuccessorSeal is keyed by the target's authority binding, never a caller's
// choice of source. It is checked again before delivering a selected field.
func (s *Local) SuccessorSeal(ctx context.Context, run ports.BudgetRun) (seal task.TakeoverSeal, intent ports.SHA256, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var text string
		if err := tx.QueryRowContext(ctx, `SELECT c.source_doc,c.source_sha,c.intent_id FROM budget_contract c
 JOIN budget_member m ON m.binding_key=c.binding_key AND m.group_id=c.group_id
 WHERE m.task_id=? AND m.parent_id='' AND c.group_id=(SELECT group_id FROM budget_group WHERE head_key=m.binding_key)`, run.Head.Location.Local).Scan(&text, &seal.Digest, &intent); err != nil {
			return err
		}
		seal.Document = ports.JSONDocument(text)
		return task.RevalidateSource(seal, seal)
	})
	return
}

// Preserve the ordered input stream, including withdrawals. The material is
// re-bound to the new task; a repair keeps its original product provenance.
func (s *Local) inheritInputs(ctx context.Context, tx *sql.Tx, from, to ports.TaskID) error {
	rows, err := inputs(ctx, tx, from)
	if err != nil {
		return err
	}
	prefix := make([]ports.InputRecord, len(rows))
	for i, row := range rows {
		prefix[i] = row.input
	}
	return record.InheritInputs(s.codec, prefix, from, to, func(in ports.InputRecord) error {
		return s.saveInput(ctx, tx, to, in)
	})
}

// VerifySuccessorExit uses the owning execution host, before a controller
// receives evidence. A settled row may outlive the process that wrote it.
func (s *Local) VerifySuccessorExit(ctx context.Context, read TakeoverRead) error {
	r := read.Snapshot.Execution
	if r != nil && provenNoLaunch(*r) {
		return nil
	}
	if r == nil || r.State != ports.RunSettled || r.Child != nil || r.Executor == nil || r.Executor.PID <= 1 || witnessedExit(ctx, s.inspector, *r.Executor, r.Executor.PID) != nil {
		return record.Error(ports.ErrExecutionUnknown)
	}
	return nil
}

// Keep predecessor rows readable for audit and receipt replay. The same
// transaction that changes the ledger head records this immutable event.
func requireCurrentTask(ctx context.Context, tx *sql.Tx, id ports.TaskID) error {
	var retired bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND kind='successor_committed')", id).Scan(&retired); err != nil {
		return err
	}
	if retired {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}
