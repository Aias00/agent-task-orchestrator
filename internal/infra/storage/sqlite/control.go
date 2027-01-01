package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	actionnotice "github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.LocalControlTx = (*Local)(nil)
var _ ports.WorktreeRemovalTx = (*Local)(nil)

const questionFields = `id,task_id,kind,question,reason,continuation,purpose_ref,answer,state,created_at,answered_at,
	(SELECT e.run_id FROM events e WHERE e.task_id=questions.task_id
	AND e.kind='question_opened' AND json_extract(e.detail_json,'$.request_id')=questions.id ORDER BY e.id DESC LIMIT 1),
	(SELECT json_extract(e.detail_json,'$.occurrence') FROM events e WHERE e.task_id=questions.task_id
	AND e.kind='question_opened' AND json_extract(e.detail_json,'$.request_id')=questions.id ORDER BY e.id DESC LIMIT 1),
	(SELECT e.detail_json FROM events e WHERE e.task_id=questions.task_id
	AND e.kind='question_answered' AND json_extract(e.detail_json,'$.request_id')=questions.id ORDER BY e.id DESC LIMIT 1),
	(SELECT json_extract(e.detail_json,'$.clarification') FROM events e WHERE e.task_id=questions.task_id
	AND e.kind='question_opened' AND json_extract(e.detail_json,'$.request_id')=questions.id ORDER BY e.id DESC LIMIT 1)`

func scanQuestion(row scanner) (q ports.Question, err error) {
	var at float64
	var answered *float64
	var occurrence, answerEvent, clarification *string
	err = row.Scan(&q.ID, &q.TaskID, &q.Kind, &q.Text, &q.Reason, &q.Continuation, &q.PurposeRef, &q.Answer, &q.State, &at, &answered, &q.RunID, &occurrence, &answerEvent, &clarification)
	if err != nil {
		return
	}
	if occurrence != nil {
		q.Occurrence, err = record.Decode[*ports.DecisionOccurrence](*occurrence)
		if err != nil {
			return
		}
	}
	if clarification != nil {
		q.Clarification, err = record.Decode[*ports.ClarificationPrompt](*clarification)
		if err != nil {
			return
		}
	}
	if answerEvent != nil {
		fields, decodeErr := record.Decode[struct {
			Decision      *ports.DecisionReceipt `json:"decision"`
			RequestSHA256 ports.SHA256           `json:"answer_request_sha256"`
		}](*answerEvent)
		if decodeErr != nil {
			return q, decodeErr
		}
		q.Decision, q.AnswerRequestSHA256 = fields.Decision, fields.RequestSHA256
	}
	q.OpenedAt = record.Time(at)
	if answered != nil {
		r := record.Time(*answered)
		q.ResolvedAt = &r
	}
	return
}

func question(ctx context.Context, tx *sql.Tx, id ports.RequestID) (ports.Question, error) {
	return scanQuestion(tx.QueryRowContext(ctx, "SELECT "+questionFields+" FROM questions WHERE id=?", id))
}

func (s *Local) Question(ctx context.Context, id ports.RequestID) (q ports.Question, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error { q, err = question(ctx, tx, id); return err })
	return
}

func (s *Local) Questions(ctx context.Context, id *ports.TaskID, state *string) (qs []ports.Question, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		qs, err = readRows(ctx, tx, scanQuestion, "SELECT "+questionFields+" FROM questions WHERE (? IS NULL OR task_id=?) AND (? IS NULL OR state=?) ORDER BY created_at,rowid", id, id, state, state)
		return err
	})
	return
}

// GlobalInboxQuestions filters mirrored and legacy workflow members before the
// trusted local CLI counts and slices the open question rows.
func (s *Local) GlobalInboxQuestions(ctx context.Context, parents *Parents) ([]ports.Question, error) {
	open := "open"
	rows, err := s.Questions(ctx, nil, &open)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	hidden := make(map[ports.TaskID]bool)
	err = parents.read(ctx, func(tx *sql.Tx) error {
		ids, err := readRows(ctx, tx, func(row scanner) (ports.TaskID, error) {
			var id ports.TaskID
			err := row.Scan(&id)
			return id, err
		}, `SELECT m.task_id FROM workflow_tasks m JOIN workflows w ON w.id=m.workflow_id
			WHERE w.id NOT LIKE 'task-%' OR coalesce(json_extract(w.state_json,'$.cluster_mirror'),0)<>0`)
		for _, id := range ids {
			hidden[id] = true
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	visible := rows[:0]
	for _, q := range rows {
		if !hidden[q.TaskID] {
			visible = append(visible, q)
		}
	}
	return visible, nil
}

func (s *Local) OpenQuestion(ctx context.Context, q ports.Question, notice *ports.Notification) (out ports.Question, err error) {
	if q.TaskID == "" || strings.TrimSpace(q.Text) == "" || q.Kind == "" {
		return out, record.Error(ports.ErrUsage)
	}
	if q.ID == "" {
		id, e := record.ID("request")
		if e != nil {
			return out, e
		}
		q.ID = ports.RequestID(id)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, q.TaskID)
		if e != nil {
			return e
		}
		prior, e := question(ctx, tx, q.ID)
		if e == nil {
			if prior.TaskID != q.TaskID || prior.Kind != q.Kind || prior.Text != q.Text || prior.Reason != q.Reason ||
				!record.Equal(prior.Continuation, q.Continuation) || !record.Equal(prior.PurposeRef, q.PurposeRef) {
				return record.Error(ports.ErrRequestConflict)
			}
			out = prior
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		policyQuestion := q.Kind == "action_policy"
		admissionQuestion := policyQuestion && q.Reason == "ACTION_POLICY_APPROVAL:"+string(ports.PolicyTaskAdmission) && t.active == nil
		if t.Stop || !policyQuestion && (t.Summary.State == "completed" || t.Summary.State == "stopped") || (q.RunID != nil && t.active != nil && !record.Equal(t.active, q.RunID)) {
			return record.Error(ports.ErrStopped)
		}
		if q.RunID == nil {
			q.RunID = t.active
		}
		now := record.Now()
		if e = s.insertQuestion(ctx, tx, t, q, now); e != nil {
			return e
		}
		inboxCommand, answerCommand := "ato inbox", "ato answer"
		if t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git" {
			inboxCommand, answerCommand = "ato cluster inbox", "ato cluster answer"
		}
		if admissionQuestion {
			if e = affectedRow(tx, ctx, ports.ErrStopped, `UPDATE tasks SET status='blocked',reason='FORBIDDEN',next_step=?,
				revision=revision+1,updated_at=? WHERE id=? AND revision=? AND stop_requested=0`,
				"Approve the task_admission action, then resume the task.", now, q.TaskID, t.Revision); e != nil {
				return e
			}
		} else if !policyQuestion {
			if e = affectedRow(tx, ctx, ports.ErrStopped, `UPDATE tasks SET status='waiting_input',reason='NEEDS_INPUT',next_step=?,
				revision=revision+1,updated_at=? WHERE id=? AND revision=? AND stop_requested=0`, "Answer "+string(q.ID)+" via "+answerCommand+".", now, q.TaskID, t.Revision); e != nil {
				return e
			}
		}
		if t.Origin.Kind == "codex" && t.Origin.SessionID != nil && *t.Origin.SessionID != "" {
			n := ports.Notification{TaskID: q.TaskID, Kind: ports.NoticeQuestion, DedupeKey: "question:" + string(q.ID), Target: t.Origin.SessionID, State: ports.NoticePending}
			n.Body = "ATO " + actionnotice.Question(q) +
				"\n请用 " + inboxCommand + " 查看并用 " + answerCommand + " 回复。任务 " + string(q.TaskID) + " · 问题 " + string(q.ID)
			if notice != nil {
				if notice.TaskID != n.TaskID || notice.Kind != n.Kind || notice.DedupeKey != n.DedupeKey || !record.Equal(notice.Target, n.Target) {
					return record.Error(ports.ErrBindingChanged)
				}
				n = *notice
			}
			if e = insertNotice(ctx, tx, n); e != nil {
				return e
			}
		} else if notice != nil {
			return record.Error(ports.ErrBindingChanged)
		}
		if e := s.markBoardPhase(ctx, tx, q.TaskID); e != nil {
			return e
		}
		out, e = question(ctx, tx, q.ID)
		return e
	})
	if err != nil {
		return ports.Question{}, err
	}
	return
}

func (s *Local) RecordAnswer(ctx context.Context, id ports.TaskID, req ports.AnswerRequest) (out ports.Question, err error) {
	if strings.TrimSpace(req.Answer) == "" || len(req.Answer) > 8192 || strings.ContainsRune(req.Answer, 0) {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		q, e := question(ctx, tx, req.QuestionID)
		if e != nil {
			return e
		}
		if q.TaskID != id {
			return record.Error(ports.ErrNotFound)
		}
		if e = checkQuestionOccurrence(q, req.OccurrenceID); e != nil {
			return e
		}
		if q.Kind == ports.ReviewBudgetQuestion {
			if _, err := task.ReviewBudget(req.Answer); err != nil {
				return err
			}
		}
		if q.Clarification != nil {
			if err := task.ValidateClarificationAnswer(q, req.Answer); err != nil {
				return err
			}
		}
		if q.State == "answered" || q.Decision != nil {
			q.State = "answered"
			if q.Answer == nil || *q.Answer != req.Answer {
				return record.Error(ports.ErrDecisionConflict)
			}
			out = q
			return nil
		}
		if q.State != "open" {
			return record.Error(ports.ErrStaleRequest)
		}
		if err := requireCurrentTask(ctx, tx, id); err != nil {
			return err
		}
		t, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		if req.OccurrenceID != "" && (t.Stop || t.Summary.State == "completed" || t.Summary.State == "stopped" ||
			t.Summary.State == "cancelled" || t.Summary.State == "awaiting_acceptance") {
			return record.Error(ports.ErrStaleRequest)
		}
		admissionQuestion := q.Kind == "action_policy" && q.Reason == "ACTION_POLICY_APPROVAL:"+string(ports.PolicyTaskAdmission) && t.active == nil
		if (q.Occurrence != nil || q.RunID != nil) && !admissionQuestion && !record.Equal(q.RunID, t.active) {
			return record.Error(ports.ErrStaleRequest)
		}
		if q.Occurrence != nil && q.Occurrence.Generation != nil {
			generation, err := watchdogGeneration(ctx, tx, t)
			if err != nil {
				return err
			}
			if !record.Equal(q.Occurrence.Generation, generation) {
				return record.Error(ports.ErrStaleRequest)
			}
		}
		now := record.Now()
		if e = affectedRow(tx, ctx, ports.ErrStaleRequest, `UPDATE questions SET answer=?,state='answered',answered_at=? WHERE id=? AND task_id=? AND state='open'`, req.Answer, now, q.ID, id); e != nil {
			return e
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET revision=revision+1,updated_at=? WHERE id=? AND revision=?`,
			now, id, t.Revision); e != nil {
			return e
		}
		detail := map[string]any{"request_id": q.ID}
		if q.Occurrence != nil {
			if decision := task.NewDecision(*q.Occurrence, req.Actor, now); decision != nil {
				detail["decision"] = decision
				if req.Key != nil {
					detail["answer_request_sha256"] = contract.RequestKeyDigest(*req.Key)
				}
			}
		}
		if _, e = s.event(ctx, tx, id, t.active, "question_answered", detail); e != nil {
			return e
		}
		if e := s.markBoardPhase(ctx, tx, q.TaskID); e != nil {
			return e
		}
		out, e = question(ctx, tx, q.ID)
		return e
	})
	return
}

func (s *Local) RecordAcceptance(ctx context.Context, expected ports.TaskRecord, req ports.AcceptRequest) (out ports.ControlReceipt, err error) {
	if len(req.Note) > contract.MaxAcceptanceNoteBytes || s.codec == nil || req.Binding != nil && !task.ValidStandaloneDecisionBinding(*req.Binding) {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		id := expected.Summary.Task.ID
		t, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		saved, e := savedAcceptance(ctx, tx, t.Summary.Task, req)
		if e != nil {
			return e
		}
		if saved != nil {
			out = *saved
			return nil
		}
		if err := requireCurrentTask(ctx, tx, id); err != nil {
			return err
		}
		if e := task.ValidateStandaloneDecision(t.TaskRecord, req.Binding); e != nil {
			return e
		}
		occurrence := task.ProductDecision(t.TaskRecord, t.active)
		if req.OccurrenceID != "" && (occurrence == nil || occurrence.ID != req.OccurrenceID ||
			req.ExpectedProduct != nil && occurrence.ProductID != *req.ExpectedProduct) {
			return record.Error(ports.ErrProductChanged)
		}
		if t.Product == nil || expected.Product == nil || t.Product.ID != expected.Product.ID || t.active == nil {
			return record.Error(ports.ErrProductChanged)
		}
		if t.Stop || t.Summary.State != "completed" || t.Summary.Blocker != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		current, e := s.standaloneDecisionCurrent(ctx, tx, t)
		if e != nil {
			return e
		}
		if !current || req.Binding != nil && req.Binding.RunID != *t.active {
			return record.Error(ports.ErrProductChanged)
		}
		if t.Acceptance != nil && task.ManualActionPending(t.TaskRecord) && !task.ManualDecisionPending(t.TaskRecord, *t.active) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		note := acceptanceNote(req.Note)
		if t.Acceptance != nil {
			prior, e := record.Decode[struct {
				Product ports.ProductID `json:"product_id"`
				Note    *ports.SHA256   `json:"attachment_sha256"`
				Run     ports.RunID     `json:"run_id"`
			}](string(t.Acceptance.Detail))
			if e != nil {
				return e
			}
			if prior.Product == t.Product.ID && prior.Run == *t.active {
				if !record.Equal(prior.Note, note) {
					return record.Error(ports.ErrDecisionConflict)
				}
				out = *t.Acceptance
				return nil
			}
		}
		if t.Revision != expected.Revision {
			return record.Error(ports.ErrBusy)
		}
		if t.Spec.CheckFiles != nil {
			if err := s.requireCompletionChecks(ctx, tx, t, t.Product.Run, t.Product, true); err != nil {
				return err
			}
		}
		criteria := []string{}
		for _, c := range t.Spec.Contract.Acceptance {
			if c.Kind == ports.ManualCriterion {
				criteria = append(criteria, c.ID)
			}
		}
		now := record.Now()
		detail := map[string]any{"disposition": "accepted", "criteria": criteria, "product_id": t.Product.ID, "base_commit": t.Spec.Base, "run_id": t.active,
			"attachment_sha256": note, "recorded_at": now}
		doc, e := record.JSON(detail)
		if e != nil {
			return e
		}
		canonical, e := s.codec.CanonicalJSON(record.Document(doc))
		if e != nil {
			return e
		}
		detail["receipt_id"] = record.Digest(canonical)
		event := map[string]any{"product_id": t.Product.ID, "base_commit": t.Spec.Base, "receipt_id": detail["receipt_id"]}
		if occurrence != nil {
			if decision := task.NewDecision(*occurrence, req.Actor, now); decision != nil {
				detail["decision"], event["decision"] = decision, decision
			}
		}
		doc, e = record.JSON(detail)
		if e != nil {
			return e
		}
		canonical, e = s.codec.CanonicalJSON(record.Document(doc))
		if e != nil {
			return e
		}
		doc = string(canonical)
		if event["decision"] != nil {
			event["decision_result"] = json.RawMessage(canonical)
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET acceptance_json=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?`, doc, record.Now(), id, t.Revision); e != nil {
			return e
		}
		event["acceptance"] = json.RawMessage(canonical)
		if _, e = s.event(ctx, tx, id, t.active, "acceptance_recorded", event); e != nil {
			return e
		}
		if standaloneFollowThrough(t) {
			if e = s.resolveNoticeFollowThrough(ctx, tx, id); e != nil {
				return e
			}
		}
		if len(criteria) > 0 {
			if e = s.enqueueCompletionOutcome(ctx, tx, id, nil); e != nil {
				return e
			}
		}
		out = ports.ControlReceipt{Task: t.Summary.Task, RunID: t.active, State: ports.EffectApplied, Detail: record.Document(doc)}
		return s.markBoardPhase(ctx, tx, id)
	})
	return
}

func (s *Local) LookupAcceptance(ctx context.Context, binding ports.TaskBinding, req ports.AcceptRequest) (out *ports.ControlReceipt, err error) {
	if req.Binding == nil || req.Target.TaskID != binding.ID {
		return nil, record.Error(ports.ErrBindingChanged)
	}
	want := *req.Binding
	var note *ports.SHA256
	if len(req.Note) > 0 {
		digest := record.Digest(req.Note)
		note = &digest
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		var doc string
		e := tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.acceptance') FROM events
			WHERE task_id=? AND run_id=? AND kind='acceptance_recorded' AND json_extract(detail_json,'$.product_id')=?
			AND json_type(detail_json,'$.acceptance')='object' ORDER BY id DESC LIMIT 1`, binding.ID, want.RunID, want.ProductID).Scan(&doc)
		if errors.Is(e, sql.ErrNoRows) {
			// The current receipt predates the expanded historical event.
			t, e := s.task(ctx, tx, binding.ID)
			if e != nil || t.Acceptance == nil {
				return e
			}
			doc = string(t.Acceptance.Detail)
		} else if e != nil {
			return e
		}
		detail, e := record.Decode[struct {
			Product ports.ProductID `json:"product_id"`
			Run     ports.RunID     `json:"run_id"`
			Note    *ports.SHA256   `json:"attachment_sha256"`
		}](doc)
		if e != nil {
			return e
		}
		if detail.Product == want.ProductID && detail.Run == want.RunID && record.Equal(detail.Note, note) {
			out = &ports.ControlReceipt{Task: binding, RunID: &want.RunID, State: ports.EffectApplied, Detail: record.Document(doc)}
		}
		return nil
	})
	return
}

func (s *Local) worktreeLock(ctx context.Context, id ports.TaskID) (ports.FileLease, error) {
	if !taskIDPattern.MatchString(string(id)) {
		return nil, record.Error(ports.ErrInvalidID)
	}
	return lock(ctx, filepath.Join(filepath.Dir(s.path), "worktree-locks", string(id)), true, false)
}

func (s *Local) SetReviewer(ctx context.Context, expected ports.TaskRecord, cfg ports.ReviewerConfig) error {
	if !json.Valid(cfg.Document) {
		return record.Error(ports.ErrInvalidJSON)
	}
	id := expected.Summary.Task.ID
	l, e := s.worktreeLock(ctx, id)
	if e != nil {
		return e
	}
	defer l.Release()
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		if err := requireCurrentTask(ctx, tx, id); err != nil {
			return err
		}
		if t.Revision != expected.Revision {
			return record.Error(ports.ErrBusy)
		}
		if publicationSendPending(t) {
			return record.Error(ports.ErrBusy)
		}
		if e = s.idle(ctx, tx, t); e != nil {
			return e
		}
		if s.codec == nil {
			return record.Error(ports.ErrInvalidJSON)
		}
		canonical, e := s.codec.CanonicalJSON(cfg.Document)
		if e != nil {
			return e
		}
		invalidate := t.Summary.State == "completed" && (t.Reviewer == nil || t.Reviewer.Digest != record.Digest(canonical))
		return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET reviewer_json=?,revision=revision+1,updated_at=?,
			status=CASE WHEN ? THEN 'blocked' ELSE status END,reason=CASE WHEN ? THEN 'REVIEW_REQUIRED' ELSE reason END,
			next_step=CASE WHEN ? THEN 'Run ato project recheck for the changed reviewer configuration.' ELSE next_step END WHERE id=? AND revision=?`,
			string(cfg.Document), record.Now(), invalidate, invalidate, invalidate, id, t.Revision)
	})
}

type removalRecord struct {
	Retirement *ports.TaskRetirementConfirmation `json:"retirement,omitempty"`
	Revision   ports.Revision                    `json:"revision"`
	Path       string                            `json:"path"`
	Ref        string                            `json:"ref"`
	Base       ports.GitOID                      `json:"base_commit"`
	Product    *ports.ProductID                  `json:"product_id"`
	Witness    *ports.RemovalWitness             `json:"witness"`
}

func (s *Local) RemoveAndRecord(ctx context.Context, expected ports.TaskRecord, effect ports.WorktreeRemoval) error {
	if effect.Validate == nil || effect.Retain == nil || effect.Remove == nil {
		return record.Error(ports.ErrUsage)
	}
	id := expected.Summary.Task.ID
	lease, err := s.worktreeLock(ctx, id)
	if err != nil {
		return err
	}
	defer lease.Release()
	var intent removalRecord
	var removed bool
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, expected.Summary.Task) {
			return record.Error(ports.ErrBindingChanged)
		}
		removed = t.removed
		if removed {
			return nil
		}
		if err = s.reviewRemoval(ctx, tx, t, expected, effect.Retirement != nil); err != nil {
			return err
		}
		intent = removalRecord{Retirement: effect.Retirement, Revision: t.Revision, Path: t.Worktree.Path, Ref: t.Worktree.Ref, Base: t.Worktree.Base}
		if t.Product != nil {
			intent.Product = &t.Product.ID
		}
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND kind IN ('worktree_removal_intent','worktree_removal_prepared')
			ORDER BY id DESC LIMIT 1`, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			if err = effect.Validate(ctx, *t.Worktree); err != nil {
				return err
			}
			_, err = s.event(ctx, tx, id, t.active, ports.WorktreeRemovalIntentEvent, intent)
			return err
		}
		if err != nil {
			return err
		}
		saved, err := record.Decode[removalRecord](raw)
		if err != nil {
			return err
		}
		witness := saved.Witness
		saved.Witness = nil
		if saved.Retirement != nil && intent.Retirement != nil && *saved.Retirement != *intent.Retirement {
			// A replacement review can supersede an interrupted retirement
			// only while the exact ledger binding still owns a checkout. The
			// new token is checked under the same lease as the original effect.
			saved.Retirement = intent.Retirement
			if !reflect.DeepEqual(saved, intent) {
				return record.Error(ports.ErrRequestUnresolved)
			}
			if err := effect.Validate(ctx, *t.Worktree); err != nil {
				return err
			}
			_, err = s.event(ctx, tx, id, t.active, ports.WorktreeRemovalIntentEvent, intent)
			return err
		}
		if !reflect.DeepEqual(saved, intent) {
			return record.Error(ports.ErrRequestUnresolved)
		}
		intent.Witness = witness
		return nil
	})
	if err != nil || removed {
		return err
	}
	if intent.Witness == nil {
		err = s.write(ctx, func(tx *sql.Tx) error {
			t, err := s.task(ctx, tx, id)
			if err != nil {
				return err
			}
			if err = s.reviewRemoval(ctx, tx, t, expected, effect.Retirement != nil); err != nil {
				return err
			}
			witness, err := effect.Retain(ctx, *t.Worktree)
			if err != nil {
				return err
			}
			if witness.Head == nil || *witness.Head == "" ||
				(t.Summary.State == "completed" && (witness.Tree == nil || *witness.Tree == "")) {
				return record.Error(ports.ErrInvalidEvidence)
			}
			intent.Witness = &witness
			_, err = s.event(ctx, tx, id, t.active, ports.WorktreeRemovalPreparedEvent, intent)
			return err
		})
		if err != nil {
			return err
		}
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if err = s.reviewRemoval(ctx, tx, t, expected, effect.Retirement != nil); err != nil {
			return err
		}
		if intent.Witness.Head == nil || *intent.Witness.Head == "" {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if err = effect.Remove(ctx, *t.Worktree, *intent.Witness); err != nil {
			return err
		}
		if err := s.finishRemoval(ctx, tx, t, *intent.Witness.Head); err != nil {
			return err
		}
		if effect.Retirement != nil {
			_, err = writeTaskHistory(ctx, tx, effect.Retirement.Actor, retirementHistoryRequest(id, *effect.Retirement))
		}
		return err
	})
}

func (s *Local) removable(ctx context.Context, tx *sql.Tx, t taskRow, expected ports.TaskRecord) error {
	if !taskBindingMatches(t.Summary.Task, expected.Summary.Task) || t.Revision != expected.Revision {
		return record.Error(ports.ErrBindingChanged)
	}
	if !t.present || (t.Summary.State != "completed" && t.Summary.State != "stopped") || task.CompletedWithFailedChecks(t.Summary) ||
		(t.HostGit != nil && t.HostGit.State != ports.EffectApplied) {
		return record.Error(ports.ErrCleanupBlocked)
	}
	return s.idleWithRemoval(ctx, tx, t, true)
}

func (s *Local) finishRemoval(ctx context.Context, tx *sql.Tx, t taskRow, head ports.GitOID) error {
	id := t.Summary.Task.ID
	var e error
	var product any
	if t.Product != nil {
		doc, e := record.Decode[record.Object](string(t.Product.Document))
		if e != nil {
			return e
		}
		if t.Summary.State == "completed" && head != "" {
			if e = doc.Set("retained_commit", head); e != nil {
				return e
			}
		}
		product, e = record.JSON(doc)
		if e != nil {
			return e
		}
	}
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET worktree_state='removed',stage_json=NULL,product_json=?,revision=revision+1,
		updated_at=? WHERE id=? AND revision=? AND worktree_state='present'`, product, record.Now(), id, t.Revision); e != nil {
		return e
	}
	_, e = s.event(ctx, tx, id, t.active, "worktree_removed", map[string]any{"head": head})
	return e
}

func (s *Local) CommitDrain(ctx context.Context, actor ports.PrincipalID, mode ports.DrainMode) (out ports.RuntimeReport, err error) {
	if mode != ports.Drain && mode != ports.Open {
		return out, record.Error(ports.ErrUsage)
	}
	l, e := lock(ctx, s.path+".maintenance.lock", true, true)
	if e != nil {
		return out, e
	}
	defer l.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(ctx, maintenanceDDL); e != nil {
			return e
		}
		out.Draining = mode == "drain"
		_, e := tx.ExecContext(ctx, `INSERT INTO runtime_maintenance(id,draining,changed_at,actor) VALUES(1,?,?,?)
			ON CONFLICT(id) DO UPDATE SET draining=excluded.draining,changed_at=excluded.changed_at,actor=excluded.actor
			WHERE runtime_maintenance.draining<>excluded.draining`, out.Draining, record.Now(), actor)
		return e
	})
	return
}

func (s *Local) IsDraining(ctx context.Context) (draining bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var err error
		draining, err = drainState(ctx, tx)
		return err
	})
	return
}

func (s *Local) insertQuestion(ctx context.Context, tx *sql.Tx, t taskRow, q ports.Question, now float64) error {
	if _, e := tx.ExecContext(ctx, `INSERT INTO questions(id,task_id,kind,question,reason,continuation,purpose_ref,state,created_at)
			VALUES(?,?,?,?,?,?,?,'open',?)`, q.ID, q.TaskID, q.Kind, q.Text, q.Reason, q.Continuation, q.PurposeRef, now); e != nil {
		return e
	}
	occurrence, e := questionOccurrence(ctx, tx, t, q)
	if e != nil {
		return e
	}
	detail := map[string]any{"request_id": q.ID, "kind": q.Kind, "occurrence": occurrence}
	if q.Clarification != nil {
		detail["clarification"] = q.Clarification
	}
	if _, e := s.event(ctx, tx, q.TaskID, q.RunID, "question_opened", detail); e != nil {
		return e
	}
	return nil
}
