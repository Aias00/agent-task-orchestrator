package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// LegacyNodeControlReceipt observes an effect committed by a v1 writer that
// did not use the Go request journal. Ambiguous rows supply no replay proof.
func (s *Local) LegacyNodeControlReceipt(ctx context.Context, b ports.TaskBinding, j ports.JournalEntry) (out *ports.ControlReceipt, err error) {
	args, err := record.Decode[record.Object](string(j.Command.Payload))
	if err != nil {
		return nil, err
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, b.ID)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, b) {
			return record.Error(ports.ErrBindingChanged)
		}
		result := ports.ControlReceipt{Task: b, State: ports.EffectApplied}
		switch j.Command.Kind {
		case ports.CommandAnswer:
			id := record.Get[ports.RequestID](args, "question_id")
			occurrence := record.Get[string](args, "occurrence_id")
			if !contract.ValidID(string(id), "request") || j.PreviousRunID == nil && occurrence == "" {
				return nil
			}
			q, err := question(ctx, tx, id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			answer := record.Get[*string](args, "answer")
			if q.TaskID != b.ID || q.ResolvedAt == nil || q.Answer == nil || !record.Equal(q.Answer, answer) {
				return nil
			}
			if occurrence != "" {
				if q.Decision == nil || q.Decision.Occurrence.ID != occurrence {
					return nil
				}
			} else if q.State != "answered" || !record.Equal(q.RunID, j.PreviousRunID) {
				return nil
			}
			detail := map[string]any{"request_id": q.ID, "task_id": b.ID, "state": "answered", "answered_at": record.Unix(*q.ResolvedAt)}
			if q.Decision != nil {
				detail["decision"] = q.Decision
				key := ports.RequestKey(j.Command.ID)
				detail["answer_recorded_by_request"] = task.AnswerRecordedBy(q, j.Command.Principal, &key)
			}
			raw, err := record.JSON(detail)
			if err != nil {
				return err
			}
			result.RunID, result.Detail = q.RunID, record.Document(raw)
		case ports.CommandAccept:
			if occurrence := record.Get[string](args, "occurrence_id"); occurrence != "" {
				saved, err := savedAcceptance(ctx, tx, b, ports.AcceptRequest{OccurrenceID: occurrence, Note: []byte(record.Get[string](args, "evidence")),
					ExpectedProduct: record.Get[*ports.ProductID](args, "product_id")})
				out = saved
				return err
			}
			if t.LegacyAdvisoryCompletion || t.Acceptance == nil || t.Product == nil || j.PreviousRunID == nil ||
				!record.Equal(t.Acceptance.RunID, j.PreviousRunID) {
				return nil
			}
			saved, err := record.Decode[record.Object](string(t.Acceptance.Detail))
			if err != nil {
				return err
			}
			note := record.Get[*string](args, "evidence")
			var digest *ports.SHA256
			if note != nil && *note != "" {
				sha := record.Digest([]byte(*note))
				digest = &sha
			}
			if record.Get[string](saved, "disposition") != "accepted" ||
				record.Get[ports.ProductID](saved, "product_id") != t.Product.ID ||
				record.Get[ports.GitOID](saved, "base_commit") != t.Spec.Base ||
				!record.Equal(record.Get[*ports.SHA256](saved, "attachment_sha256"), digest) {
				return nil
			}
			result.RunID, result.Detail = t.Acceptance.RunID, t.Acceptance.Detail
		case ports.CommandRecover:
			run := record.Get[ports.RunID](args, "run_id")
			token := record.Get[ports.SHA256](args, "recovery_token")
			digest := record.Get[ports.SHA256](args, "evidence_sha256")
			if !contract.ValidID(string(run), "run") || !contract.ValidSHA(token) || !contract.ValidSHA(digest) || j.Command.Principal == "" {
				return nil
			}
			var raw string
			err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='runtime_reconciliation'
				AND json_extract(detail_json,'$.recovery_token')=? ORDER BY id LIMIT 1`, b.ID, run, token).Scan(&raw)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			saved, err := record.Decode[record.Object](raw)
			if err != nil {
				return err
			}
			if record.Get[ports.TaskID](saved, "task_id") != b.ID || record.Get[ports.RunID](saved, "run_id") != run ||
				record.Get[ports.PrincipalID](saved, "actor") != j.Command.Principal ||
				record.Get[ports.SHA256](saved, "evidence_sha256") != digest ||
				record.Get[string](saved, "state") != "operator_reconciled" {
				return nil
			}
			result.RunID, result.Detail = &run, record.Document(raw)
		default:
			return nil
		}
		out = &result
		return nil
	})
	return
}
