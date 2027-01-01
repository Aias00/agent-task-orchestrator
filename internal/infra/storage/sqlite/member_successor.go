package sqlite

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func workflowLedger(ctx context.Context, tx *sql.Tx) budget.BudgetQuery {
	q := BudgetQuery(ctx, tx)
	yes := true
	q.Workflow = &yes
	return q
}

func (s *Parents) MemberBudget(ctx context.Context, loc ports.ExecutionLocation) (out *ports.BudgetSnapshot, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		q := workflowLedger(ctx, tx)
		v, e := q.LocalHead(loc.Local)
		if e != nil || v == nil {
			return e
		}
		out, e = q.IdleHead(loc)
		return e
	})
	return
}

func (s *Parents) MemberGrant(ctx context.Context, run ports.BudgetRun) (prior task.SuccessorIdentity, seal task.TakeoverSeal, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		q := workflowLedger(ctx, tx)
		if _, e := q.LiveBudget(run); e != nil {
			return e
		}
		var e error
		prior, e = q.PredecessorIdentity(run.Head.Location)
		if e == nil && prior.Subject.Generation != nil && *prior.Subject.Generation+1 == run.Head.Location.Key.Generation {
			seal, _, e = q.PredecessorSeal(run.Head.Location)
		}
		return e
	})
	return
}

// The parent lease excludes launches. A new execution-side read under the
// writer fence checks all local source rows, including the private evidence.
func (s *Parents) CommitMemberSuccessor(ctx context.Context, local *Local, read TakeoverRead, m ports.ParentTransition, t task.FrozenTransfer, seed *ports.BudgetHistory) error {
	b := t.Old.Summary.Task
	if local == nil || m.Lease != nil || !m.GraphChange || m.Before.Task.ID != m.After.Task.ID || b.ParentID == nil || *b.ParentID != m.Before.Task.ID || read.Evidence.Location.Key.Task != b.ID || read.Evidence.Location.Site.Instance != local.instance {
		return record.Error(ports.ErrBindingChanged)
	}
	maintenance, err := lock(ctx, s.taskDB+".maintenance.lock", false, true)
	if err != nil {
		return err
	}
	defer maintenance.Release()
	return s.write(ctx, func(tx *sql.Tx) error {
		return local.write(ctx, func(taskTx *sql.Tx) error {
			fresh := TakeoverRead{Snapshot: read.Snapshot}
			if e := local.bindTakeoverRead(ctx, taskTx, b, b, read.Evidence.Location, &fresh); e != nil {
				return e
			}
			if !reflect.DeepEqual(read.Evidence, fresh.Evidence) || !reflect.DeepEqual(t.Old, fresh.Task) {
				return record.Error(ports.ErrStaleRequest)
			}
			if e := local.VerifySuccessorExit(ctx, fresh); e != nil {
				return e
			}
			if seed != nil {
				h, e := local.budgetHistory(ctx, taskTx, t.Transfer.Run.Head, read.Snapshot.Version)
				if e != nil {
					return e
				}
				if !reflect.DeepEqual(h, *seed) {
					return record.Error(ports.ErrStaleRequest)
				}
			}
			return s.saveTransition(ctx, tx, m, &budget.MemberChange{Transfer: t, Seed: seed})
		})
	})
}

// The task ID is stable across generations. Reopening its current task row
// would read a different producer. Resolve only the archived event selected
// by the immutable seal, then check the same projection and recipient.
func (s *Local) archivedMemberLeaf(ctx context.Context, b ports.TaskBinding, placement ports.ExecutionSite, target ports.ExecutionLocation, ref task.SourceRef) (out TakeoverRead, err error) {
	loc, e := task.ExecutionLocation(b, s.instance)
	bad := record.Error(ports.ErrBindingChanged)
	if e != nil || loc != ref.Source || loc.Site != placement || !task.ExecutionSuccessor(loc, target) || loc.Site != target.Site {
		return out, bad
	}
	out.selected = &ref
	out.Evidence.Location = loc
	err = s.read(ctx, func(tx *sql.Tx) error {
		current, e := s.task(ctx, tx, loc.Local)
		if e != nil {
			return e
		}
		native, e := watchdogBinding(ctx, tx, current)
		if e != nil {
			return e
		}
		if !ports.Equal(native.Generation, &target.Key.Generation) || !ports.Equal(native.ParentID, &target.Key.Parent) || native.ChildName != target.Key.Child {
			return bad
		}
		proof, e := s.historicContract(ctx, tx, loc, loc.Key.Generation)
		if e != nil {
			return e
		}
		run, e := s.run(ctx, tx, current, ref.Run)
		if e != nil {
			return e
		}
		if run.Preparation == nil || !ports.Equal(run.Preparation.Generation, &loc.Key.Generation) || run.State != ports.RunSettled {
			return bad
		}
		if ref.Kind == "diff_ref" {
			diff, e := readAttemptDiff(ctx, tx, loc.Local, ports.AttemptSelector{Run: ref.Run, Attempt: ref.Attempt})
			if e != nil {
				return e
			}
			digest, e := task.EvidenceDigest("takeover_diff/v1", diff)
			if e != nil || digest != ref.Content || diff.Dispatch != ref.Event || !ports.Equal(diff.Generation, &loc.Key.Generation) {
				return bad
			}
			out.leaf = string(digest)
			out.Evidence.References = []task.SourceRef{ref}
			return nil
		}
		if ref.Kind == "blocker" && ref.Field == "outcome" {
			for _, state := range []ports.TaskState{"blocked", "stopped"} {
				last, err := settlementProof(ctx, tx, run, state)
				if err != nil || last != ref.Event {
					continue
				}
				if err = out.offer(ref, "blocker", "outcome", string(state)); err != nil {
					return err
				}
				if out.Evidence.References[len(out.Evidence.References)-1] == ref {
					return nil
				}
			}
			return bad
		}
		var kind, raw string
		if e = tx.QueryRowContext(ctx, "SELECT kind,detail_json FROM events WHERE task_id=? AND run_id=? AND id=?", loc.Local, ref.Run, ref.Event).Scan(&kind, &raw); e != nil {
			return e
		}
		doc, e := record.Decode[record.Object](raw)
		if e != nil || record.Get[ports.Attempt](doc, "attempt") != ref.Attempt {
			return bad
		}
		spec, e := contract.ReadFrozenTask(proof.Document, proof.Spec, b.Repository, "")
		if e != nil {
			return e
		}
		if proof.Reviewer != nil {
			out.Evidence.Reviewer = proof.Reviewer.Digest
		}
		out.Evidence.Binding = task.StallBinding{Run: ref.Run, Attempt: ref.Attempt, Dispatch: record.Get[ports.EventID](doc, "dispatch_id"), Product: record.Get[ports.ProductID](doc, "product_id")}
		return s.offerResult(ctx, tx, spec, &out, kind, doc, ref)
	})
	return
}
