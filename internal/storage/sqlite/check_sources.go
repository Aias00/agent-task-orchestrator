package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// bindCheckSources enriches the read projection from the same snapshot as the
// check rows. Old writers did not link a row to a dispatch and can leave the
// optional evidence unknown.
func (s *Local) bindCheckSources(ctx context.Context, tx *sql.Tx, checks []ports.CheckReceipt) error {
	type batchKey struct {
		run     ports.RunID
		attempt ports.Attempt
	}
	type batch struct {
		dispatch checkDispatch
		event    ports.EventID
		rows     map[int64]bool
	}
	batches := map[batchKey]batch{}
	for i := range checks {
		proof := &checks[i].Proof
		b := &proof.Binding
		if b.RunID == nil || b.Attempt == nil || proof.RowID == nil {
			continue
		}
		key := batchKey{*b.RunID, *b.Attempt}
		source, loaded := batches[key]
		if !loaded {
			var raw, finished string
			err := tx.QueryRowContext(ctx, `SELECT opened.id,opened.detail_json,finished.detail_json FROM events finished
				JOIN events opened ON opened.task_id=finished.task_id AND opened.run_id=finished.run_id
				 AND opened.kind='verification_dispatch_open' AND opened.id=json_extract(finished.detail_json,'$.dispatch_id')
				WHERE finished.task_id=? AND finished.run_id=? AND finished.kind='checks_finished'
				 AND json_extract(finished.detail_json,'$.attempt')=? AND opened.id<finished.id
				ORDER BY finished.id DESC LIMIT 1`, b.TaskID, key.run, key.attempt).Scan(&source.event, &raw, &finished)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				d, err := record.Decode[checkDispatch](raw)
				if err != nil {
					return err
				}
				doc, err := record.Decode[record.Object](finished)
				if err != nil {
					return err
				}
				if d.Source == "checks" && d.Attempt == key.attempt && d.Binding != nil && d.Binding.Version == 1 && d.Binding.Source != "" && d.Revision != nil &&
					record.Get[ports.SHA256](doc, "input_sha256") == d.Input &&
					record.Equal(record.Get[*ports.Revision](doc, "input_revision"), d.Revision) &&
					record.Equal(record.Get[*ports.ProductID](doc, "product_id"), d.Product) {
					source.dispatch = d
					source.rows = map[int64]bool{}
					for _, id := range record.Get[[]int64](doc, "check_row_ids") {
						source.rows[id] = true
					}
				}
			}
			batches[key] = source
		}
		d := source.dispatch
		if !source.rows[*proof.RowID] || b.Base == nil || d.Base != *b.Base ||
			b.ProductID != nil && !record.Equal(d.Product, b.ProductID) {
			continue
		}
		proof.Instance = d.Binding.Source
		proof.Event = &ports.EventRef{SourceInstance: d.Binding.Source, TaskID: b.TaskID, RunID: b.RunID, ID: source.event}
		b.Generation = d.Binding.Generation
		b.Input = &ports.InputSnapshot{Revision: *d.Revision, Digest: d.Input, Ref: d.Snapshot}
	}
	return nil
}

// VerificationSnapshot evaluates a persisted product and its check rows in
// one read transaction. It does not inspect the worktree or execute commands.
func (s *Local) VerificationSnapshot(ctx context.Context, target ports.TaskBinding, history bool) (checks []ports.CheckReceipt, criteria []ports.CriterionEvidence, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, target) {
			return record.Error(ports.ErrBindingChanged)
		}
		f := task.CriterionFacts{TaskID: target.ID, RunID: t.active, Base: t.Spec.Base, Generation: target.Generation,
			LegacyAdvisory: t.LegacyAdvisoryCompletion}
		if t.Product != nil && t.active != nil && t.Product.Run.RunID == *t.active &&
			t.Product.Base == t.Spec.Base && !t.LegacyAdvisoryCompletion {
			p := t.Product
			f.ProductID = &p.ID
			if p.InputRevision != nil && p.InputSHA256 != nil {
				rows, err := inputs(ctx, tx, target.ID)
				if err != nil {
					return err
				}
				if ports.Revision(len(rows)) == *p.InputRevision {
					f.Inputs = &ports.InputSnapshot{Revision: *p.InputRevision, Digest: *p.InputSHA256}
				}
			}
		}
		f.Checks, err = s.checkRows(ctx, tx, latestChecks+"SELECT "+checkFields+",0 FROM checks c JOIN latest l ON c.run_id=l.run_id AND c.attempt IS l.attempt WHERE c.task_id=? ORDER BY c.id",
			target.ID, f.RunID, f.RunID, target.ID)
		if err != nil {
			return err
		}
		if err = s.bindCheckSources(ctx, tx, f.Checks); err != nil {
			return err
		}
		if t.active != nil {
			var attempt ports.Attempt
			if err = tx.QueryRowContext(ctx, `SELECT coalesce(max(json_extract(detail_json,'$.attempt')),0)
				FROM events WHERE task_id=? AND run_id=?
				AND kind IN ('worker_started','verification_dispatch_open','checks_finished')`, target.ID, *t.active).Scan(&attempt); err != nil {
				return err
			}
			if attempt > 0 {
				f.Attempt = &attempt
			}
		}
		if target.Generation == nil && t.Acceptance != nil && t.Summary.State == "completed" && !t.Stop {
			if err = s.bindAcceptanceSource(ctx, tx, t.Acceptance, &f); err != nil {
				return err
			}
		}
		criteria = task.CriterionEvidence(t.Spec.Contract.Acceptance, f)
		for i := range criteria {
			row := &criteria[i]
			if row.State != "passed" || row.Reason != nil {
				continue
			}
			reason := "missing_closed_inputs"
			if row.Criterion.Kind == ports.ManualCriterion {
				reason = "human_decision"
			} else if row.Source == nil || row.Source.Event == nil {
				reason = "missing_dispatch_binding"
			}
			row.Reason = &reason
		}
		if !history {
			checks = f.Checks
			return nil
		}
		checks, err = s.checkRows(ctx, tx, latestChecks+"SELECT "+checkFields+`,
			NOT EXISTS(SELECT 1 FROM latest l WHERE c.run_id=l.run_id AND c.attempt IS l.attempt) FROM checks c WHERE c.task_id=? ORDER BY c.id`,
			target.ID, f.RunID, f.RunID, target.ID)
		if err != nil {
			return err
		}
		return s.bindCheckSources(ctx, tx, checks)
	})
	return
}

func (s *Local) bindAcceptanceSource(ctx context.Context, tx *sql.Tx, r *ports.ControlReceipt, f *task.CriterionFacts) error {
	d, err := record.Decode[record.Object](string(r.Detail))
	if err != nil {
		return err
	}
	run := record.Get[*ports.RunID](d, "run_id")
	receipt := record.Get[string](d, "receipt_id")
	if run == nil || receipt == "" || record.Get[string](d, "disposition") != "accepted" || !record.Equal(run, f.RunID) {
		return nil
	}
	b := ports.ProofBinding{TaskID: f.TaskID, RunID: run,
		ProductID: record.Get[*ports.ProductID](d, "product_id"), Base: record.Get[*ports.GitOID](d, "base_commit")}
	p := &ports.ProofRef{Source: ports.ProofHuman, Instance: s.instance, ReceiptID: receipt, Binding: b}
	ref := ports.EventRef{SourceInstance: s.instance, TaskID: f.TaskID, RunID: run}
	err = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='acceptance_recorded'
		AND json_extract(detail_json,'$.receipt_id')=? ORDER BY id DESC LIMIT 1`, f.TaskID, run, receipt).Scan(&ref.ID)
	if err == nil {
		p.Event = &ref
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	f.Acceptance, f.Accepted = p, true
	f.AcceptedIDs = record.Get[[]string](d, "criteria")
	return nil
}
