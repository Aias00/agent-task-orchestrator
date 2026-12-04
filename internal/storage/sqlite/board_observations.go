package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// BoardObservations collects one page from a local read transaction. Only
// question references and their occurrence bindings leave the execution host.
func (s *Local) BoardObservations(ctx context.Context, after ports.TaskID) (out []ports.BoardObservation, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var products, handoffs []ports.TaskID
		scan := func(row scanner) (ports.BoardObservation, error) {
			sample, hasProduct, hasHandoff, err := scanBoardObservation(row)
			if hasHandoff {
				handoffs = append(handoffs, sample.TaskID)
			}
			if hasProduct {
				products = append(products, sample.TaskID)
			}
			return sample, err
		}
		rows, e := readRows(ctx, tx, scan, `
			SELECT t.id,t.active_run_id,t.revision,
				coalesce((SELECT max(ev.id) FROM events ev WHERE ev.task_id=t.id),0),
				(SELECT count(*) FROM runs r WHERE r.task_id=t.id),
				`+boardWorkerStartsSQL+`,
				coalesce(json_extract(t.stage_json,'$.stage_id'),''),
				coalesce(r.kind='recheck' OR EXISTS(
					SELECT 1 FROM events ev WHERE ev.task_id=t.id AND ev.run_id=r.id AND ev.kind='run_prepared'
					AND (json_extract(ev.detail_json,'$.checks_only')=1 OR json_extract(ev.detail_json,'$.verification_only')=1)),0),
				(SELECT ev.created_at FROM events ev WHERE ev.task_id=t.id AND ev.run_id=r.id
					AND ev.kind='execution_stage_changed'
					AND json_extract(ev.detail_json,'$.stage')=json_extract(t.stage_json,'$.stage_id')
					ORDER BY ev.id DESC LIMIT 1),
				CASE WHEN r.phase='running' AND r.settled_at IS NULL AND NOT t.stop_requested
					AND w.run_id=r.id AND w.revision=t.revision AND w.evidence_complete=1
					AND json_extract(w.metrics_json,'$.owner_disposition')='live' THEN w.sampled_at END,
				coalesce(json_extract(w.metrics_json,'$.execution'),''),
				coalesce(json_extract(w.metrics_json,'$.child_disposition'),''),
				t.product_json IS NOT NULL AND t.product_json<>'null' AND r.phase='settled' AND r.outcome='completed',
				(SELECT json_extract(ev.detail_json,'$.generation') FROM events ev
				 WHERE ev.task_id=t.id AND t.origin_kind='child_task' AND ev.kind='dependency_manifest'
					AND json_extract(ev.detail_json,'$.version')=1
					AND json_extract(ev.detail_json,'$.producer') IN ('parent_admission','parent_readmission')
					AND json_extract(ev.detail_json,'$.spec_sha256')=t.spec_sha256
					AND json_extract(ev.detail_json,'$.worktree')=t.worktree_path
					AND json_extract(ev.detail_json,'$.repo_key')=t.repo_key
					AND json_extract(ev.detail_json,'$.repo_root')=t.repo_root ORDER BY ev.id DESC LIMIT 1),
				EXISTS(SELECT 1 FROM events WHERE task_id=t.id AND kind='host_check_handoff_opened')
			FROM tasks t JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
			LEFT JOIN watchdog_state w ON w.task_id=t.id
			WHERE t.id>? AND t.origin_kind IN ('cluster','child_task','cluster_host_git')
				AND (t.status NOT IN ('completed','stopped','cancelled') OR t.updated_at>=?)
			ORDER BY t.id LIMIT ?`, after, record.Now()-300, ports.BoardObservationBatchSize)
		if e != nil || len(rows) == 0 {
			return e
		}

		// Bind the second batch to exactly the task/run pairs selected above.
		ids := make([]ports.TaskID, len(rows))
		byID := make(map[ports.TaskID]*ports.BoardObservation, len(rows))
		for i := range rows {
			ids[i] = rows[i].TaskID
			byID[ids[i]] = &rows[i]
		}
		for _, id := range products {
			if err := s.boardProduct(ctx, tx, byID[id]); err != nil {
				return err
			}
		}
		for _, id := range handoffs {
			row, err := s.task(ctx, tx, id)
			if err != nil {
				return err
			}
			sample := byID[id]
			sample.HostCheck, err = s.boardHostCheck(ctx, tx, row, sample.RunID)
			if err != nil {
				return err
			}
		}
		arg, e := record.JSON(ids)
		if e != nil {
			return e
		}
		questions, e := tx.QueryContext(ctx, `
			WITH open AS (
				SELECT q.id,q.task_id, row_number() OVER (PARTITION BY q.task_id ORDER BY q.id) AS position
				FROM questions q JOIN json_each(?) ids ON ids.value=q.task_id
				WHERE q.state='open')
			SELECT q.id,q.task_id,e.run_id,json_extract(e.detail_json,'$.occurrence'),e.created_at
			FROM open q LEFT JOIN events e ON e.id=(
				SELECT ev.id FROM events ev WHERE ev.task_id=q.task_id AND ev.kind='question_opened'
					AND json_extract(ev.detail_json,'$.request_id')=q.id ORDER BY ev.id DESC LIMIT 1)
			WHERE q.position<=? ORDER BY q.task_id,q.position`, arg, ports.BoardQuestionLimit+1)
		if e != nil {
			return e
		}
		defer questions.Close()
		for questions.Next() {
			var q ports.BoardQuestion
			var id ports.TaskID
			var run *ports.RunID
			var raw *string
			var opened *float64
			if err := questions.Scan(&q.ID, &id, &run, &raw, &opened); err != nil {
				return err
			}
			sample := byID[id]
			if run != nil && !record.Equal(run, sample.RunID) {
				continue
			}
			if len(sample.Questions) == ports.BoardQuestionLimit {
				sample.QuestionsPartial = true
				continue
			}
			if raw != nil {
				q.Occurrence, e = record.Decode[*ports.DecisionOccurrence](*raw)
				if e != nil {
					return e
				}
			}
			if opened != nil {
				at := record.Time(*opened)
				q.OpenedAt = &at
			}
			sample.Questions = append(sample.Questions, q)
		}
		out = rows
		return questions.Err()
	})
	return
}

func scanBoardObservation(row scanner) (out ports.BoardObservation, product, handoff bool, err error) {
	var sampled, changed *float64
	var activity string
	var child ports.ProcessDisposition
	err = row.Scan(&out.TaskID, &out.RunID, &out.Revision, &out.Cursor, &out.ExecutionCount, &out.WorkerStarts, &out.Stage,
		&out.ChecksOnly, &changed, &sampled, &activity, &child, &product, &out.Generation, &handoff)
	if sampled != nil {
		at := record.Time(*sampled).UTC()
		if age := time.Since(at); age >= 0 && age <= ports.WorkerActivityTTL {
			out.RunActive = true
			out.ActiveWorkerAt = &at
			switch child {
			case ports.ProcessLive, ports.ProcessAbsent, ports.ProcessExited:
				active := child == ports.ProcessLive
				out.ActiveWorker = &active
			}
			switch activity {
			case "active", "quiet", "progressing":
				out.Activity = activity
			}
		}
	}
	switch out.Stage {
	case "implement", "review_rework", "verification_repair", "verify", "review":
	default:
		out.Stage = ""
	}
	if changed != nil && out.Stage != "" {
		at := record.Time(*changed)
		out.StageSince = &at
	}
	return
}

func boardStage(doc ports.JSONDocument) string {
	stage := record.Get[string](record.Get[record.Object](record.Object{"raw": doc}, "raw"), "stage_id")
	switch stage {
	case "implement", "review_rework", "verification_repair", "verify", "review":
		return stage
	default:
		return ""
	}
}

func (s *Local) boardProduct(ctx context.Context, tx *sql.Tx, sample *ports.BoardObservation) error {
	t, err := s.task(ctx, tx, sample.TaskID)
	if err != nil {
		return err
	}
	p := t.Product
	if p == nil || p.Run.RunID != *sample.RunID {
		return nil
	}
	proof := ports.BoardVerifiedProduct{ID: p.ID}
	if p.InputSHA256 != nil {
		proof.InputSHA = *p.InputSHA256
	}
	if sample.Generation != nil {
		err = tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.input_digest') FROM events
			WHERE task_id=? AND kind='dependency_manifest' AND json_extract(detail_json,'$.generation')=?
				AND json_extract(detail_json,'$.spec_sha256')=? AND json_extract(detail_json,'$.worktree')=?
				AND json_extract(detail_json,'$.producer') IN ('parent_admission','parent_readmission')
			ORDER BY id DESC LIMIT 1`, sample.TaskID, sample.Generation, t.Spec.Digest, t.Worktree.Path).Scan(&proof.ManifestSHA)
		if err != nil {
			return err
		}
	}
	if err = s.requireCompletionChecks(ctx, tx, t, p.Run, p, true); err != nil {
		if record.Is(err, ports.ErrChecksRequired) || record.Is(err, ports.ErrInvalidEvidence) {
			return nil
		}
		return err
	}
	var checked float64
	err = tx.QueryRowContext(ctx, `SELECT created_at FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished'
		AND json_extract(detail_json,'$.product_id')=? AND json_extract(detail_json,'$.input_sha256')=?
		AND json_extract(detail_json,'$.passed')=1 ORDER BY id DESC LIMIT 1`,
		sample.TaskID, sample.RunID, proof.ID, proof.InputSHA).Scan(&checked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	at := record.Time(checked).UTC()
	proof.ChecksPassedAt = &at
	if t.Reviewer != nil {
		if len(t.Reviewer.Members) > 0 {
			err = s.requirePanelApproval(ctx, tx, t, p, *sample.RunID, true)
			if err != nil && !record.Is(err, ports.ErrInvalidEvidence) {
				return err
			}
			if err == nil {
				proof.ReviewerSHA = t.Reviewer.Digest
			}
		} else {
			var approved bool
			err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT run_id=? AND product_id=? AND reviewer_sha256=? AND verdict='approve'
				FROM reviews WHERE task_id=? AND reviewer_kind<>'panel' ORDER BY id DESC LIMIT 1),0)`,
				sample.RunID, proof.ID, t.Reviewer.Digest, sample.TaskID).Scan(&approved)
			if err != nil {
				return err
			}
			if approved {
				proof.ReviewerSHA = t.Reviewer.Digest
			}
		}
	}
	sample.Product = &proof
	return nil
}
