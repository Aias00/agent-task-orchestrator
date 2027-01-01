package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) bindTaskCheckSources(ctx context.Context, tx *sql.Tx, id ports.TaskID, checks []ports.CheckReceipt) error {
	if len(checks) == 0 {
		return nil
	}
	t, err := s.task(ctx, tx, id)
	if err != nil {
		return err
	}
	return s.bindCheckSourcesForSpec(ctx, tx, checks, t.Spec)
}

// bindCheckSourcesForSpec enriches check rows from the same snapshot. Older
// rows can lack the dispatch linkage needed to attest to their source.
func (s *Local) bindCheckSourcesForSpec(ctx context.Context, tx *sql.Tx, checks []ports.CheckReceipt, spec ports.FrozenSpec) error {
	if spec.CheckFiles != nil {
		return s.bindProtectedCheckSources(ctx, tx, spec, checks)
	}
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
				if d.Source == "checks" && contract.ValidSHA(d.Input) && d.Attempt == key.attempt && d.Binding != nil && d.Binding.Version == 1 && d.Binding.Source != "" && d.Revision != nil &&
					d.Binding.CheckFiles == "" && d.Binding.Spec == spec.Digest &&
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
func (s *Local) VerificationSnapshot(ctx context.Context, target ports.TaskBinding, history bool) ([]ports.CheckReceipt, []ports.CriterionEvidence, error) {
	return s.verificationSnapshot(ctx, target, history, nil)
}

type goalVerification struct {
	revision      ports.Revision
	failedProduct ports.ProductID
}

// GoalVerificationSnapshot uses the normal criterion evaluator with a bounded
// receipt read. A failed run may have checked a current, unretained product.
func (s *Local) GoalVerificationSnapshot(ctx context.Context, expected ports.TaskRecord, failedProduct ports.ProductID) ([]ports.CheckReceipt, []ports.CriterionEvidence, error) {
	return s.verificationSnapshot(ctx, expected.Summary.Task, false, &goalVerification{expected.Revision, failedProduct})
}

// The retry owns publication, not the command batch. Cross that run boundary
// only when the retry ledger and the product independently name the same
// verification run and the closed check batch still covers this candidate.
func (s *Local) hostVerificationCurrent(ctx context.Context, tx *sql.Tx, t taskRow) (bool, error) {
	if t.active == nil || !task.HostVerificationMatches(t.TaskRecord, *t.active) {
		return false, nil
	}
	h, err := receiptFromProduct(t.Product)
	if err != nil || h.Spec != t.Spec.Digest || (h.State != "pending" && h.State != "blocked" && h.State != "completed") {
		return false, nil
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT e.detail_json FROM events e
		JOIN runs r ON r.task_id=e.task_id AND r.id=e.run_id
		WHERE e.task_id=? AND e.run_id=? AND e.kind='host_git_finalization' AND r.kind=? AND r.phase='settled'
		ORDER BY e.id DESC LIMIT 1`, t.Summary.Task.ID, *t.active, ports.RunHostGit).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	saved, err := record.Decode[hostReceipt](raw)
	if err != nil || saved.Run != h.Run || saved.Verified != h.Verified || saved.Product != h.Product ||
		saved.Spec != h.Spec || saved.Base != h.Base || saved.Branch != h.Branch || saved.State != h.State ||
		saved.Expected != h.Expected || saved.Tree != h.Tree || saved.Commit != h.Commit ||
		!record.Equal(saved.Published, h.Published) || !record.Equal(saved.Reason, h.Reason) {
		return false, nil
	}
	attempt, err := s.outcomeCheckAttempt(ctx, tx, t, t.Product)
	return attempt > 0, err
}

func (s *Local) verificationSnapshot(ctx context.Context, target ports.TaskBinding, history bool, goal *goalVerification) (checks []ports.CheckReceipt, criteria []ports.CriterionEvidence, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, target) || goal != nil && t.Revision != goal.revision {
			return record.Error(ports.ErrBindingChanged)
		}
		f := task.CriterionFacts{TaskID: target.ID, RunID: t.active, Base: t.Spec.Base, Generation: target.Generation,
			CheckFilesSHA256: t.Spec.CheckFilesDigest()}
		productRunActive := t.Product != nil && t.active != nil && t.Product.Run.RunID == *t.active
		hostRunActive, err := s.hostVerificationCurrent(ctx, tx, t)
		if err != nil {
			return err
		}
		if t.Product != nil && (productRunActive || hostRunActive) && t.Product.Base == t.Spec.Base {
			p := t.Product
			f.ProductID = &p.ID
			if p.InputRevision != nil && p.InputSHA256 != nil && contract.ValidSHA(*p.InputSHA256) {
				count, err := verificationInputCount(ctx, tx, target.ID, goal != nil)
				if err != nil {
					return err
				}
				if count == *p.InputRevision {
					f.Inputs = &ports.InputSnapshot{Revision: count, Digest: *p.InputSHA256}
				}
			}
		}
		if goal != nil && goal.failedProduct != "" && t.active != nil && !t.Stop &&
			t.Summary.State == "blocked" && t.Summary.Blocker != nil && *t.Summary.Blocker == "CHECKS_FAILED" {
			f.ProductID = &goal.failedProduct
			f.Inputs, err = goalRunInputs(ctx, tx, target.ID, *t.active)
			if err != nil {
				return err
			}
		}
		fields := checkFields
		limit := ""
		checkRunID := f.RunID
		// Host publication uses a short-lived finalization run as the active
		// run, while the checks belong to the worker run that produced the
		// candidate. Preserve that evidence in status instead of presenting an
		// empty check set for the publication run.
		if hostRunActive {
			checkRunID = &t.Product.Run.RunID
			f.RunID = checkRunID
		}
		if goal != nil {
			if len(t.Spec.Contract.Acceptance) > ports.TaskGoalCriterionLimit {
				return record.Error(ports.ErrInputLimit)
			}
			diagnostic := "NULL"
			if t.Spec.CheckFiles != nil {
				diagnostic = "c.diagnostic_json"
			}
			fields = `c.id,c.task_id,c.run_id,c.attempt,c.criterion_id,c.state,c.receipt_id,'',` + diagnostic + `,c.product_id,c.base_commit`
			limit = " LIMIT 257"
			if f.Inputs == nil || !contract.ValidSHA(f.Inputs.Digest) {
				f.ProductID = nil
			}
		}
		f.Checks, err = s.checkRows(ctx, tx, latestChecks+"SELECT "+fields+",0 FROM checks c JOIN latest l ON c.run_id=l.run_id AND c.attempt IS l.attempt WHERE c.task_id=? ORDER BY c.id"+limit,
			target.ID, checkRunID, checkRunID, target.ID)
		if err != nil {
			return err
		}
		if goal != nil && len(f.Checks) > 256 {
			return record.Error(ports.ErrInputLimit)
		}
		if err = s.bindCheckSourcesForSpec(ctx, tx, f.Checks, t.Spec); err != nil {
			return err
		}
		if checkRunID != nil {
			var attempt ports.Attempt
			if err = tx.QueryRowContext(ctx, `SELECT coalesce(max(json_extract(detail_json,'$.attempt')),0)
				FROM events WHERE task_id=? AND run_id=?
				AND kind IN ('worker_started','verification_dispatch_open','checks_finished')`, target.ID, *checkRunID).Scan(&attempt); err != nil {
				return err
			}
			if attempt > 0 {
				f.Attempt = &attempt
			}
		}
		if target.Generation == nil && t.Acceptance != nil && t.Summary.State == "completed" && !t.Stop &&
			(productRunActive || hostRunActive && task.StandaloneDecisionRunMatches(t.TaskRecord, *t.active)) {
			if err = s.bindAcceptanceSource(ctx, tx, t.Acceptance, t.active, &f); err != nil {
				return err
			}
		}
		criteria = task.CriterionEvidence(t.Spec.Contract.Acceptance, f)
		annotateCriterionEvidenceReasons(criteria, f.Inputs)
		if !history {
			checks = f.Checks
			return nil
		}
		checks, err = s.checkRows(ctx, tx, latestChecks+"SELECT "+checkFields+`,
			NOT EXISTS(SELECT 1 FROM latest l WHERE c.run_id=l.run_id AND c.attempt IS l.attempt) FROM checks c WHERE c.task_id=? ORDER BY c.id`,
			target.ID, checkRunID, checkRunID, target.ID)
		if err != nil {
			return err
		}
		return s.bindCheckSourcesForSpec(ctx, tx, checks, t.Spec)
	})
	return
}

// annotateCriterionEvidenceReasons keeps legacy evidence visibly limited when
// it lacks a closed input snapshot. A current check with a valid dispatch and
// input binding is already fully applicable and must remain eligible evidence.
func annotateCriterionEvidenceReasons(criteria []ports.CriterionEvidence, inputs *ports.InputSnapshot) {
	for i := range criteria {
		row := &criteria[i]
		if row.State != "passed" || row.Reason != nil {
			continue
		}
		reason := ""
		switch {
		case row.Criterion.Kind == ports.ManualCriterion:
			reason = "human_decision"
		case row.Source == nil || row.Source.Event == nil:
			reason = "missing_dispatch_binding"
		case row.Source.Binding.Input == nil || inputs == nil || !contract.ValidSHA(row.Source.Binding.Input.Digest) || !contract.ValidSHA(inputs.Digest):
			reason = "missing_closed_inputs"
		}
		if reason != "" {
			row.Reason = &reason
		}
	}
}

func (s *Local) bindAcceptanceSource(ctx context.Context, tx *sql.Tx, r *ports.ControlReceipt, decisionRun *ports.RunID, f *task.CriterionFacts) error {
	d, err := record.Decode[record.Object](string(r.Detail))
	if err != nil {
		return err
	}
	run := record.Get[*ports.RunID](d, "run_id")
	receipt := record.Get[string](d, "receipt_id")
	if run == nil || receipt == "" || record.Get[string](d, "disposition") != "accepted" || !record.Equal(run, decisionRun) {
		return nil
	}
	b := ports.ProofBinding{TaskID: f.TaskID, RunID: run,
		ProductID: record.Get[*ports.ProductID](d, "product_id"), Base: record.Get[*ports.GitOID](d, "base_commit")}
	p := &ports.ProofRef{Source: ports.ProofHuman, Instance: s.instance, ReceiptID: receipt, Binding: b}
	ref := ports.EventRef{SourceInstance: s.instance, TaskID: f.TaskID, RunID: run}
	err = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='acceptance_recorded'
		AND json_extract(detail_json,'$.receipt_id')=? AND json_extract(detail_json,'$.product_id')=?
		AND json_extract(detail_json,'$.base_commit')=? ORDER BY id DESC LIMIT 1`, f.TaskID, run, receipt, b.ProductID, b.Base).Scan(&ref.ID)
	if err == nil {
		p.Event = &ref
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	f.Acceptance, f.Accepted = p, true
	f.AcceptedIDs = record.Get[[]string](d, "criteria")
	return nil
}

func verificationInputCount(ctx context.Context, tx *sql.Tx, id ports.TaskID, metadataOnly bool) (ports.Revision, error) {
	if !metadataOnly {
		rows, err := inputs(ctx, tx, id)
		return ports.Revision(len(rows)), err
	}
	var count ports.Revision
	err := tx.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE task_id=? AND kind='task_input_stored'", id).Scan(&count)
	return count, err
}

func goalRunInputs(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID) (*ports.InputSnapshot, error) {
	var snapshot ports.InputSnapshot
	var revision *ports.Revision
	var digest *ports.SHA256
	err := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.revision'),json_extract(detail_json,'$.sha256')
		FROM events WHERE task_id=? AND run_id=? AND kind='task_input_snapshot' ORDER BY id DESC LIMIT 1`, id, run).Scan(&revision, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || revision == nil || digest == nil {
		return nil, err
	}
	count, err := verificationInputCount(ctx, tx, id, true)
	if err != nil || count != *revision || !contract.ValidSHA(*digest) {
		return nil, err
	}
	snapshot.Revision, snapshot.Digest = *revision, *digest
	return &snapshot, nil
}
