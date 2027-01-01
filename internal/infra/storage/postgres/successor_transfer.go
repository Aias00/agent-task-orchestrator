package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

func (s *Store) SuccessorHead(ctx context.Context, b ports.TaskBinding) (snap *ports.BudgetSnapshot, prior task.SuccessorIdentity, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var raw string
		e := tx.QueryRow(ctx, "SELECT location FROM ato_cluster.budget_member WHERE task_id=$1 ORDER BY generation DESC LIMIT 1", b.ID).Scan(&raw)
		if errors.Is(e, pgx.ErrNoRows) {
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
		q := s.BudgetQuery(ctx, tx)
		snap, e = q.IdleHead(loc)
		if e != nil {
			return e
		}
		if b.Kind == ports.StandaloneTask {
			prior, e = q.PredecessorIdentity(loc)
		}
		return e
	})
	return
}

// All writes to an old standalone task first lock the same task row. The
// contract permanently fences the source, even after the next run settles.
func activeStandalone(ctx context.Context, tx pgx.Tx, id ports.TaskID) error {
	var advanced bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ato_cluster.budget_member m
 JOIN ato_cluster.budget_contract c ON c.source_binding=m.binding_key
 WHERE m.task_id=$1 AND m.parent_id='')`, id).Scan(&advanced); err != nil {
		return err
	}
	if advanced {
		return record.Error(ports.ErrBindingChanged)
	}
	return nil
}

func (s *Store) SuccessorCursor(ctx context.Context, b ports.TaskBinding) (out ports.SHA256, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		row, e := s.task(ctx, tx, b.ID, false)
		if e != nil {
			return e
		}
		out, e = s.successorCursor(ctx, tx, row, b)
		return e
	})
	return
}

func (s *Store) successorCursor(ctx context.Context, tx pgx.Tx, t clusterRow, b ports.TaskBinding) (ports.SHA256, error) {
	if b.Kind != ports.StandaloneTask || !reflect.DeepEqual(t.Task, b) {
		return "", record.Error(ports.ErrBindingChanged)
	}
	if err := activeStandalone(ctx, tx, b.ID); err != nil {
		return "", err
	}
	var snap observed
	if t.Status != "blocked" && t.Status != "stopped" || t.Placement.Reserved || t.PublishRun != nil || t.Lease != nil ||
		json.Unmarshal(t.snapshot, &snap) != nil || snap.Execution.Run == nil || snap.Execution.State != "idle" || !snap.Execution.Verified {
		return "", record.Error(ports.ErrNotResumable)
	}
	p, err := pending(ctx, tx, b.ID)
	if err != nil {
		return "", err
	}
	if p != nil {
		return "", record.Error(ports.ErrBusy)
	}
	var seq int64
	if err = tx.QueryRow(ctx, "SELECT COALESCE(max(seq),0) FROM ato_cluster.commands WHERE task_id=$1", b.ID).Scan(&seq); err != nil {
		return "", err
	}
	input, err := s.inputPrefixVersion(ctx, tx, b.ID)
	if err != nil {
		return "", err
	}
	return task.EvidenceDigest("successor_cursor/v1", []any{b, t.Version, t.Spec.Digest, t.Status, t.Desired, snap, seq, input})
}

func (s *Store) ClusterSuccessorReceipt(ctx context.Context, c ports.Caller, key ports.RequestKey) (out task.ClusterSuccessorReceipt, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var raw json.RawMessage
		var digest ports.SHA256
		e := tx.QueryRow(ctx, `SELECT digest,receipt FROM ato_cluster.requests WHERE cluster_id=$1 AND principal=$2 AND operation='successor_create' AND request_id=$3`, s.Cluster, c.Principal, key).Scan(&digest, &raw)
		if errors.Is(e, pgx.ErrNoRows) {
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
func (s *Store) CommitStandaloneSuccessor(ctx context.Context, x task.ClusterTransfer) (task.ClusterSuccessorReceipt, error) {
	var out task.ClusterSuccessorReceipt
	i, req := x.Request, x.Frozen
	b := req.Old.Summary.Task
	if i.Operation != "successor_create" || i.Caller.Authority != ports.ClusterAuthority || i.Caller.Principal == "" || i.Caller.Principal != req.Witness.IdentityArchive().Operator ||
		i.TaskID == nil || *i.TaskID != b.ID || !contract.ValidSHA(i.Digest) || !contract.ValidRequestKey(string(i.Key)) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err := s.tx(ctx, false, true, func(tx pgx.Tx) error {
		if err := s.requestLock(ctx, tx, i); err != nil {
			return err
		}
		doc, err := s.request(ctx, tx, i)
		if err != nil {
			return err
		}
		if doc != nil {
			if json.Unmarshal(doc, &out) != nil || out.Source != b.ID || out.Digest != i.Digest || out.Intent != req.Intent {
				return record.Error(ports.ErrRequestConflict)
			}
			return nil
		}
		if err = requireAdmission(ctx, tx); err != nil {
			return err
		}
		t, err := s.task(ctx, tx, b.ID, true)
		if err != nil {
			return err
		}
		cursor, err := s.successorCursor(ctx, tx, t, b)
		if err != nil {
			return err
		}
		var src task.TakeoverSource
		var observed observed
		if cursor != x.Cursor || t.Spec.Digest != req.Old.Spec.Digest || json.Unmarshal(req.Current.Document, &src) != nil ||
			json.Unmarshal(t.snapshot, &observed) != nil || observed.Execution.Run == nil || *observed.Execution.Run != src.Evidence.Binding.Run ||
			src.Evidence.Location != x.Head.Location || src.Evidence.State != t.Status {
			return record.Error(ports.ErrStaleRequest)
		}
		input, err := s.inputPrefixVersion(ctx, tx, b.ID)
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
		local, err := record.ID("task")
		if err != nil {
			return err
		}
		run, err := record.ID("run")
		if err != nil {
			return err
		}
		f := ports.ClusterTask{Task: ports.TaskBinding{ID: ports.TaskID(target), Repository: t.Task.Repository, Node: t.Task.Node}, Placement: t.Placement, Spec: req.Witness.Contract.Spec, RawSpec: req.Witness.Contract.Spec.Document}
		f.Placement.LocalTaskID = ports.TaskID(local)
		next, _, err := s.admitTask(ctx, tx, ports.ClusterAdmission{Request: i, Kind: ports.CommandSubmit, Frozen: &f})
		if err != nil {
			return err
		}
		rows, err := clusterInputs(ctx, tx, b.ID)
		if err != nil {
			return err
		}
		if err = record.InheritInputs(s.Codec, rows, b.ID, next.Task.ID, func(in ports.InputRecord) error {
			doc, err := record.EncodeInput(in)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "INSERT INTO ato_cluster.task_inputs(task_id,revision,record) VALUES($1,$2,$3::jsonb)", in.TaskID, in.Revision, doc)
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
		cmd, err := s.insertCommand(ctx, tx, next, ports.CommandSubmit, i.Caller.Principal, payload)
		if err != nil {
			return err
		}
		q := s.BudgetQuery(ctx, tx)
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
		if _, err = tx.Exec(ctx, "UPDATE ato_cluster.tasks SET control_version=control_version+1,updated_at=clock_timestamp() WHERE task_id=$1", b.ID); err != nil {
			return err
		}
		out = task.ClusterSuccessorReceipt{Intent: req.Intent, Digest: i.Digest, Source: b.ID, Target: next.Task.ID, Run: submit.Run, Command: cmd.ID, Group: d.Group, Version: d.Version, Seal: req.Current.Digest, Diff: req.Witness.Contract.DiffSHA}
		result, err := record.JSON(out)
		if err != nil {
			return err
		}
		if err = s.saveRequest(ctx, tx, i, result); err != nil {
			return err
		}
		if err = s.bindIngress(ctx, tx, next.Task, &cmd.ID); err != nil {
			return err
		}
		return s.traceDAG(ctx, tx, next.Task.ID, []ports.LifecycleEntry{{TaskID: next.Task.ID, CommandID: cmd.ID, Kind: "task_admitted", State: "queued", Facts: map[string]any{"business_origin": "successor", "node_id": next.Placement.Node.Node, "node_instance": next.Placement.Node.Instance}}})
	})
	if err != nil {
		return task.ClusterSuccessorReceipt{}, err
	}
	return out, nil
}
