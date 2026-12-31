package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type protectedCheckBatch struct {
	dispatch ports.EventRef
	started  ports.EventID
	attempt  ports.Attempt
	result   ports.CheckExecutionResult
	receipts []ports.CheckReceipt
}

// readProtectedCheckBatch validates the complete terminal batch, even if the
// caller only needs one receipt. A nil batch means the evidence is unusable.
func (s *Local) readProtectedCheckBatch(ctx context.Context, tx *sql.Tx, spec ports.FrozenSpec, task ports.TaskID, run ports.RunID, finished ports.EventID) (*protectedCheckBatch, error) {
	if spec.CheckFiles == nil {
		return nil, nil
	}
	return s.readNativeCheckBatch(ctx, tx, spec, task, run, finished)
}

// readNativeCheckBatch verifies the binding and all receipts for an original
// batch. The protected-file path additionally requires executor registration.
func (s *Local) readNativeCheckBatch(ctx context.Context, tx *sql.Tx, spec ports.FrozenSpec, task ports.TaskID, run ports.RunID, finished ports.EventID) (*protectedCheckBatch, error) {
	out := &protectedCheckBatch{
		dispatch: ports.EventRef{SourceInstance: s.instance, TaskID: task, RunID: &run},
		result:   ports.CheckExecutionResult{Event: finished},
	}
	var opened, terminal, resolved string
	err := tx.QueryRowContext(ctx, `SELECT o.id,o.detail_json,f.detail_json,r.detail_json FROM events f
		JOIN events o ON o.task_id=f.task_id AND o.run_id=f.run_id AND o.kind='verification_dispatch_open'
			AND o.id=json_extract(f.detail_json,'$.dispatch_id') AND o.id<f.id
		JOIN events r ON r.task_id=f.task_id AND r.run_id=f.run_id AND r.kind='verification_dispatch_resolved'
			AND json_extract(r.detail_json,'$.dispatch_id')=o.id AND r.id>f.id
		WHERE f.id=? AND f.task_id=? AND f.run_id=? AND f.kind='checks_finished'
		ORDER BY r.id DESC LIMIT 1`, finished, task, run).Scan(&out.dispatch.ID, &opened, &terminal, &resolved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dispatch, err := record.Decode[checkDispatch](opened)
	if err != nil {
		return nil, nil
	}
	end, err := record.Decode[struct {
		checkDispatch
		Passed  *bool            `json:"passed"`
		Failure *ports.ErrorCode `json:"failure"`
		Failed  []string         `json:"failed_criteria"`
		Rows    []int64          `json:"check_row_ids"`
	}](terminal)
	if err != nil || end.Passed == nil || end.Rows == nil || end.Failed == nil {
		return nil, nil
	}
	resolution, err := record.Decode[struct {
		Source  string           `json:"source"`
		Passed  *bool            `json:"passed"`
		Failure *ports.ErrorCode `json:"failure"`
		Binding *checkBindingV1  `json:"check_binding"`
	}](resolved)
	if err != nil || resolution.Source != "checks" || !record.Equal(resolution.Passed, end.Passed) ||
		!record.Equal(resolution.Failure, end.Failure) || !reflect.DeepEqual(resolution.Binding, dispatch.Binding) ||
		end.Failure != nil && *end.Failure != ports.ErrProductChanged && *end.Failure != ports.ErrGuardrailViolation {
		return nil, nil
	}
	profile, err := record.JSON(spec.Contract.Acceptance)
	if err != nil {
		return nil, err
	}
	b := dispatch.Binding
	if b == nil || b.Version != 1 || b.Source != s.instance || spec.CheckFiles != nil && b.Node != nil ||
		b.Spec != spec.Digest || b.CheckFiles != spec.CheckFilesDigest() || b.Criteria != record.Digest([]byte(profile)) ||
		dispatch.Source != "checks" || dispatch.Attempt < 1 || dispatch.Attempt != end.Attempt ||
		dispatch.Base != spec.Base || dispatch.Revision == nil || !contract.ValidSHA(dispatch.Input) ||
		dispatch.Product == nil || !contract.ValidProduct(*dispatch.Product) ||
		!reflect.DeepEqual(b, end.Binding) || !record.Equal(dispatch.Product, end.Product) ||
		dispatch.Input != end.Input || !record.Equal(dispatch.Revision, end.Revision) {
		return nil, nil
	}
	if spec.CheckFiles != nil {
		out.started, err = checkExecutionRegistration(ctx, tx, task, run, out.dispatch.ID, &finished)
		if err != nil || out.started == 0 {
			return nil, err
		}
	}

	out.attempt = dispatch.Attempt
	out.receipts, err = s.checkRows(ctx, tx, `SELECT `+checkFields+`,0 FROM checks c
		WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id`, task, run, out.attempt)
	if err != nil {
		return nil, err
	}
	if len(out.receipts) != len(end.Rows) {
		return nil, nil
	}
	input := ports.InputSnapshot{Revision: *dispatch.Revision, Digest: dispatch.Input, Ref: dispatch.Snapshot}
	binding := ports.ProofBinding{TaskID: task, RunID: &run, Attempt: &out.attempt, Base: &dispatch.Base,
		ProductID: dispatch.Product, Input: &input, Generation: b.Generation}
	for i := range out.receipts {
		row := &out.receipts[i]
		doc, err := record.Decode[record.Object](string(row.RawDiagnostic))
		if err != nil || doc["delegated_receipt"] != nil || row.Proof.RowID == nil || *row.Proof.RowID != end.Rows[i] {
			return nil, nil
		}
		row.Proof.Event = &out.dispatch
		row.Proof.Binding.Input, row.Proof.Binding.Generation = binding.Input, binding.Generation
		row.CheckFilesSHA256 = b.CheckFiles
	}
	// A drifted row may have no product. Its receipt still hashes the original
	// dispatch candidate and is usable only as a diagnostic of the failed batch.
	failed, err := s.validateCheckReceipts(spec, ports.CheckSet{
		Binding: binding, Dispatch: &out.dispatch, ExpectedInputs: input,
		Passed: *end.Passed, Failure: end.Failure, Receipts: out.receipts,
	})
	if err != nil || !slices.Equal(failed, end.Failed) {
		return nil, nil
	}
	out.result.Passed, out.result.Failure, out.result.Failed = *end.Passed, end.Failure, end.Failed
	return out, nil
}

func (s *Local) bindProtectedCheckSources(ctx context.Context, tx *sql.Tx, spec ports.FrozenSpec, checks []ports.CheckReceipt) error {
	type batchKey struct {
		task    ports.TaskID
		run     ports.RunID
		attempt ports.Attempt
	}
	batches := map[batchKey]map[int64]ports.ProofRef{}
	for i := range checks {
		row := &checks[i]
		b := row.Proof.Binding
		if b.RunID == nil || b.Attempt == nil || row.Proof.RowID == nil {
			continue
		}
		key := batchKey{b.TaskID, *b.RunID, *b.Attempt}
		proofs, loaded := batches[key]
		if !loaded {
			var event ports.EventID
			err := tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished'
				AND json_extract(detail_json,'$.attempt')=? ORDER BY id DESC LIMIT 1`, key.task, key.run, key.attempt).Scan(&event)
			if err == nil {
				batch, err := s.readProtectedCheckBatch(ctx, tx, spec, key.task, key.run, event)
				if err != nil {
					return err
				}
				if batch != nil && batch.result.Failure == nil {
					proofs = make(map[int64]ports.ProofRef, len(batch.receipts))
					for _, receipt := range batch.receipts {
						proofs[*receipt.Proof.RowID] = receipt.Proof
					}
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			batches[key] = proofs
		}
		if proof, ok := proofs[*row.Proof.RowID]; ok {
			row.Proof = proof
			row.CheckFilesSHA256 = spec.CheckFilesDigest()
		}
	}
	return nil
}

func checkExecutionRegistration(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID, dispatch ports.EventID, finished *ports.EventID) (ports.EventID, error) {
	var id ports.EventID
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events WHERE task_id=? AND run_id=? AND kind=?
		AND json_extract(detail_json,'$.dispatch_id')=? AND id>? AND (? IS NULL OR id<?) ORDER BY id DESC LIMIT 1`,
		task, run, ports.CheckExecutionStartedEvent, dispatch, dispatch, finished, finished).Scan(&id, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	start, err := record.Decode[checkExecutionStart](raw)
	if err != nil || !contract.ValidID(start.ID, "check") || !contract.ValidSHA(start.Manifest) ||
		start.Executor.PID <= 0 || start.Executor.Birth == "" {
		return 0, nil
	}
	return id, nil
}
