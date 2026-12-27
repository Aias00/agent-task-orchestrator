package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.VerificationRecheckTx = (*Local)(nil)

func (s *Local) SettleRecheck(ctx context.Context, o ports.RunOutcome, observe func(context.Context) error) (out ports.RunRecord, err error) {
	if observe == nil || o.State != "completed" || o.Reason != nil {
		return out, record.Error(ports.ErrInvalidEvidence)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		out, err = s.settleRun(ctx, tx, o, observe)
		return err
	})
	if err != nil {
		return ports.RunRecord{}, err
	}
	return out, nil
}

func (s *Local) recheckEvidence(ctx context.Context, tx *sql.Tx, t taskRow, r ports.RunRecord, o *ports.RunOutcome) error {
	p := o.Product
	if r.Kind != ports.RunRecheck || r.Preparation == nil || !r.Preparation.VerificationOnly || o.State != "completed" ||
		o.Reason != nil || p == nil || p.Run.RunID != r.Binding.RunID || p.ID == "" || t.Worktree == nil || ports.BranchName(p.Branch) != ports.BranchName(t.Worktree.Ref) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	task, run := o.Run.Task.ID, o.Run.RunID
	rows, err := inputs(ctx, tx, task)
	if err != nil {
		return err
	}
	if ports.Revision(len(rows)) != o.ExpectedInputs.Revision {
		return record.Error(ports.ErrInputPending)
	}
	snapshot, err := s.snapshot(ctx, tx, o.Run, rows, false)
	if err != nil {
		return err
	}
	if snapshot.Digest != o.ExpectedInputs.Digest || snapshot.Revision != o.ExpectedInputs.Revision ||
		p.InputRevision == nil || *p.InputRevision != snapshot.Revision || p.InputSHA256 == nil || *p.InputSHA256 != snapshot.Digest {
		return record.Error(ports.ErrBindingChanged)
	}
	var attempt ports.Attempt
	var passed bool
	var product *ports.ProductID
	var revision *ports.Revision
	var digest *ports.SHA256
	err = tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.attempt'),json_extract(detail_json,'$.passed'),
		json_extract(detail_json,'$.product_id'),json_extract(detail_json,'$.input_revision'),json_extract(detail_json,'$.input_sha256')
		FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished' ORDER BY id DESC LIMIT 1`, task, run).
		Scan(&attempt, &passed, &product, &revision, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return record.Error(ports.ErrChecksRequired)
	}
	if err != nil {
		return err
	}
	if !passed || attempt != o.Run.Attempt || !record.Equal(product, &p.ID) ||
		!record.Equal(revision, &snapshot.Revision) || !record.Equal(digest, &snapshot.Digest) {
		return record.Error(ports.ErrChecksRequired)
	}
	var original hostReceipt
	if t.Spec.Contract.CommitOnCompletion {
		if t.Product == nil || t.Product.ID != p.ID || t.Product.Base != p.Base {
			return record.Error(ports.ErrProductChanged)
		}
		original, err = receiptFromProduct(t.Product)
		if err != nil {
			return err
		}
		if original.State != "completed" || original.Spec != t.Spec.Digest || original.Published == nil || original.Commit != *original.Published ||
			original.Commit == "" || original.Tree == "" || original.Run == "" || original.Verified == "" || original.Product != p.ID ||
			original.Base != p.Base || original.Branch != ports.BranchName(p.Branch) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		// The old coverage remains the source of truth, including revision 0.
		if t.Product.InputRevision != nil && (!record.Equal(t.Product.InputRevision, p.InputRevision) ||
			!record.Equal(t.Product.InputSHA256, p.InputSHA256)) || t.Product.InputRevision == nil && snapshot.Revision != 0 {
			return record.Error(ports.ErrInputPending)
		}
	}
	if t.Reviewer != nil {
		if len(t.Reviewer.Members) == 0 {
			if err = s.recheckSingleApproval(ctx, tx, t, *p, run, original.Verified, snapshot, r.Preparation.ChecksOnly); err != nil {
				return err
			}
		} else if err = s.recheckPanelApproval(ctx, tx, t, p, run, original.Verified, snapshot, r.Preparation.ChecksOnly); err != nil {
			return err
		}
	}
	if original.Published != nil {
		// Update verification provenance while retaining every field of the
		// publication receipt and the original covered-input reference.
		doc, err := record.Decode[record.Object](string(t.Product.Document))
		if err != nil {
			return err
		}
		if err = doc.Set("run_id", run); err != nil {
			return err
		}
		if err = doc.Set("checks_sha256", p.ChecksSHA256); err != nil {
			return err
		}
		value, err := record.JSON(doc)
		if err != nil {
			return err
		}
		p.Document = record.Document(value)
	}
	_, err = s.event(ctx, tx, task, &run, "recheck_completed", map[string]any{"passed": true, "checks_passed": true,
		"checks_only": r.Preparation.ChecksOnly, "product_id": p.ID})
	return err
}

type approvalApplicability struct {
	ReviewID int64            `json:"review_id"`
	Product  ports.ProductID  `json:"product_id"`
	Base     ports.GitOID     `json:"base_commit"`
	Config   ports.SHA256     `json:"reviewer_sha256"`
	Spec     ports.SHA256     `json:"spec_sha256"`
	Input    snapshotDocument `json:"input"`
}

func (s *Local) recheckSingleApproval(ctx context.Context, tx *sql.Tx, t taskRow, p ports.Product, run, publishedSource ports.RunID, snapshot ports.InputSnapshot, reuse bool) error {
	id := t.Summary.Task.ID
	var prior ports.RunID
	var rowID int64
	var product *ports.ProductID
	var config *ports.SHA256
	var verdict string
	var outcome *string
	var kind ports.ProviderKind
	err := tx.QueryRowContext(ctx, `SELECT v.id,v.run_id,v.product_id,v.reviewer_sha256,v.verdict,r.outcome,v.reviewer_kind
		FROM reviews v JOIN runs r ON r.task_id=v.task_id AND r.id=v.run_id WHERE v.task_id=? ORDER BY v.id DESC LIMIT 1`, id).
		Scan(&rowID, &prior, &product, &config, &verdict, &outcome, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return record.Error("REVIEW_REQUIRED")
	}
	if err != nil {
		return err
	}
	if !record.Equal(product, &p.ID) || !record.Equal(config, &t.Reviewer.Digest) || kind != t.Reviewer.Agent.Kind || verdict != "approve" ||
		(!reuse && prior != run) || (reuse && (prior == run || prior != publishedSource && (outcome == nil || *outcome != "completed"))) {
		return record.Error("REVIEW_REQUIRED")
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='single_review_applicability'
		AND json_extract(detail_json,'$.review_id')=? ORDER BY id DESC LIMIT 1`, id, prior, rowID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return record.Error("REVIEW_REQUIRED")
	}
	if err != nil {
		return err
	}
	saved, err := record.Decode[approvalApplicability](raw)
	if err != nil {
		return err
	}
	if saved.Product != p.ID || saved.Base != p.Base || saved.Spec != t.Spec.Digest || saved.Config != *config ||
		saved.Input.Revision != snapshot.Revision || saved.Input.Digest != snapshot.Digest {
		return record.Error("REVIEW_REQUIRED")
	}
	return nil
}

func (s *Local) recheckPanelApproval(ctx context.Context, tx *sql.Tx, t taskRow, p *ports.Product, run, publishedSource ports.RunID, snapshot ports.InputSnapshot, reuse bool) error {
	g, err := s.group(ctx, tx, t.Summary.Task.ID, nil)
	if err != nil {
		return err
	}
	if g == nil {
		return record.Error("REVIEW_REQUIRED")
	}
	prior := g.Binding.Run.RunID
	if reuse == (prior == run) {
		return record.Error("REVIEW_REQUIRED")
	}
	rows, err := inputs(ctx, tx, t.Summary.Task.ID)
	if err != nil {
		return err
	}
	b := g.Binding.Run
	saved, err := s.snapshot(ctx, tx, b, rows, false)
	if err != nil || saved.Revision != snapshot.Revision || saved.Digest != snapshot.Digest {
		return record.Error("REVIEW_REQUIRED")
	}
	strict, target := !reuse, run
	if reuse && prior == publishedSource {
		strict, target = true, publishedSource
	}
	if err = s.requirePanelApproval(ctx, tx, t, p, target, strict); record.Is(err, ports.ErrInvalidEvidence) {
		return record.Error("REVIEW_REQUIRED")
	}
	return err
}
