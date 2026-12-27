package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

var _ ports.DecisionRows = (*Local)(nil)

func questionOccurrence(ctx context.Context, tx *sql.Tx, t taskRow, q ports.Question) (ports.DecisionOccurrence, error) {
	generation, err := watchdogGeneration(ctx, tx, t)
	if err != nil {
		return ports.DecisionOccurrence{}, err
	}
	var input ports.SHA256
	if q.RunID != nil {
		var snapshot string
		err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='task_input_snapshot' ORDER BY id DESC LIMIT 1`,
			q.TaskID, q.RunID).Scan(&snapshot)
		if err == nil {
			d, err := record.Decode[snapshotDocument](snapshot)
			if err != nil {
				return ports.DecisionOccurrence{}, err
			}
			input = d.Digest
		} else if !errors.Is(err, sql.ErrNoRows) {
			return ports.DecisionOccurrence{}, err
		}
	}
	if input == "" {
		rows, err := inputs(ctx, tx, q.TaskID)
		if err != nil {
			return ports.DecisionOccurrence{}, err
		}
		docs := make([]ports.JSONDocument, 0, len(rows))
		for _, row := range rows {
			docs = append(docs, row.doc)
		}
		input, err = contract.Digest(docs)
		if err != nil {
			return ports.DecisionOccurrence{}, err
		}
	}
	return task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: q.TaskID, QuestionID: q.ID, RunID: q.RunID,
		Generation: generation, InputSHA256: input}), nil
}

func checkQuestionOccurrence(q ports.Question, expected string) error {
	if expected != "" && (q.Occurrence == nil || q.Occurrence.ID != expected) {
		return record.Error(ports.ErrStaleRequest)
	}
	return nil
}

func (s *Local) ReadDecision(ctx context.Context, id ports.TaskID, occurrence string) (out ports.DecisionReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.decision') FROM events
			WHERE task_id=? AND kind IN ('question_answered','acceptance_recorded')
			AND json_extract(detail_json,'$.decision.occurrence.occurrence_id')=? ORDER BY id LIMIT 1`, id, occurrence).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return record.Error(ports.ErrNotFound)
		}
		if err != nil {
			return err
		}
		out, err = record.Decode[ports.DecisionReceipt](raw)
		return err
	})
	return
}

func savedAcceptance(ctx context.Context, tx *sql.Tx, b ports.TaskBinding, req ports.AcceptRequest) (*ports.ControlReceipt, error) {
	if req.OccurrenceID == "" {
		return nil, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.decision_result') FROM events
		WHERE task_id=? AND kind='acceptance_recorded' AND json_extract(detail_json,'$.decision.occurrence.occurrence_id')=?
		ORDER BY id LIMIT 1`, b.ID, req.OccurrenceID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	saved, err := record.Decode[struct {
		Attachment *ports.SHA256         `json:"attachment_sha256"`
		Decision   ports.DecisionReceipt `json:"decision"`
	}](raw)
	if err != nil {
		return nil, err
	}
	if req.ExpectedProduct != nil && saved.Decision.Occurrence.ProductID != *req.ExpectedProduct {
		return nil, record.Error(ports.ErrProductChanged)
	}
	if binding := req.Binding; binding != nil && (saved.Decision.Occurrence.ProductID != binding.ProductID ||
		!record.Equal(saved.Decision.Occurrence.RunID, &binding.RunID)) {
		return nil, record.Error(ports.ErrProductChanged)
	}
	if !record.Equal(saved.Attachment, acceptanceNote(req.Note)) {
		return nil, record.Error(ports.ErrDecisionConflict)
	}
	return &ports.ControlReceipt{Task: b, RunID: saved.Decision.Occurrence.RunID, State: ports.EffectApplied, Detail: record.Document(raw)}, nil
}

func (s *Local) ReplayAcceptance(ctx context.Context, id ports.TaskID, req ports.AcceptRequest) (out *ports.ControlReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var e error
		out, e = savedAcceptance(ctx, tx, ports.TaskBinding{ID: id}, req)
		return e
	})
	return
}

func acceptanceNote(note []byte) *ports.SHA256 {
	if len(note) == 0 {
		return nil
	}
	d := record.Digest(note)
	return &d
}
