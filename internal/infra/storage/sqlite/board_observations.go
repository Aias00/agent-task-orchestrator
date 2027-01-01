package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// BoardObservations collects one page of bounded facts from a local read
// transaction. Question exports contain references, occurrence bindings and
// optional public topics. Raw questions stay on the execution node.
func (s *Local) BoardObservations(ctx context.Context, after ports.TaskID) (out []ports.BoardObservation, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		migrated, err := migrationTableExists(ctx, tx, "migrated_execution_tasks")
		if err != nil {
			return err
		}
		origin := `t.origin_kind IN ('cluster','child_task','cluster_host_git')`
		if migrated {
			origin += ` OR EXISTS (SELECT 1 FROM migrated_execution_tasks m WHERE ` + migratedExecutionMatch + `)`
		}
		var products, handoffs []ports.TaskID
		now := time.Now()
		scan := func(row scanner) (ports.BoardObservation, error) {
			sample, hasProduct, hasHandoff, err := scanBoardObservation(row, s.instance, now)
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
				r.phase='running' AND r.settled_at IS NULL AND NOT t.stop_requested,r.phase='settled',
				`+boardSampleColumns+`,
				t.product_json IS NOT NULL AND t.product_json<>'null',
				(SELECT json_extract(ev.detail_json,'$.generation') FROM events ev
				 WHERE ev.task_id=t.id AND t.origin_kind='child_task' AND ev.kind='dependency_manifest'
					AND json_extract(ev.detail_json,'$.version')=1
					AND json_extract(ev.detail_json,'$.producer') IN ('parent_admission','parent_readmission')
					AND json_extract(ev.detail_json,'$.spec_sha256')=t.spec_sha256
					AND json_extract(ev.detail_json,'$.worktree')=t.worktree_path
					AND json_extract(ev.detail_json,'$.repo_key')=t.repo_key
					AND json_extract(ev.detail_json,'$.repo_root')=t.repo_root ORDER BY ev.id DESC LIMIT 1),
				EXISTS(SELECT 1 FROM events WHERE task_id=t.id AND kind='host_check_handoff_opened'),
				(SELECT a.id FROM watchdog_alerts a WHERE a.task_id=t.id AND a.run_id=r.id AND a.code='EXECUTION_STALLED'
					AND a.state='active' AND a.last_seen=w.sampled_at ORDER BY a.first_seen DESC LIMIT 1)
			FROM tasks t JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id
			LEFT JOIN watchdog_state w ON w.task_id=t.id
			WHERE t.id>? AND (`+origin+`)
				AND (t.status NOT IN ('passed','completed','stopped','cancelled') OR t.updated_at>=?)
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
				SELECT q.id,q.task_id,q.kind,q.question,q.reason,json_extract(e.detail_json,'$.occurrence') AS occurrence,e.created_at,
					row_number() OVER (PARTITION BY q.task_id ORDER BY q.id) AS position
				FROM questions q JOIN json_each(?) ids ON ids.value=q.task_id
				JOIN tasks t ON t.id=q.task_id
				JOIN events e ON e.id=(
					SELECT ev.id FROM events ev WHERE ev.task_id=q.task_id AND ev.kind='question_opened'
						AND json_extract(ev.detail_json,'$.request_id')=q.id ORDER BY ev.id DESC LIMIT 1)
				WHERE q.state='open' AND e.run_id=t.active_run_id)
			SELECT q.id,q.task_id,q.kind,q.occurrence,q.created_at,q.question,q.reason FROM open q
			WHERE q.position<=? ORDER BY q.task_id,q.position`, arg, ports.BoardQuestionLimit+1)
		if e != nil {
			return e
		}
		defer questions.Close()
		for questions.Next() {
			var q ports.BoardQuestion
			var current ports.Question
			var id ports.TaskID
			var raw *string
			var opened *float64
			if err := questions.Scan(&q.ID, &id, &current.Kind, &raw, &opened, &current.Text, &current.Reason); err != nil {
				return err
			}
			sample := byID[id]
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
			q.ReviewBudget = current.Kind == ports.ReviewBudgetQuestion
			if topic := notice.DecisionTopic(current); topic != "" {
				q.Topic, _ = json.Marshal(topic)
			}
			sample.Questions = append(sample.Questions, q)
		}
		out = rows
		return questions.Err()
	})
	return
}

func scanBoardObservation(row scanner, instance ports.InstanceID, now time.Time) (out ports.BoardObservation, product, handoff bool, err error) {
	var changed *float64
	var running, settled bool
	var sample boardSample
	var alert *string
	err = row.Scan(&out.TaskID, &out.RunID, &out.Revision, &out.Cursor, &out.ExecutionCount, &out.WorkerStarts, &out.Stage,
		&out.ChecksOnly, &changed, &running, &settled, &sample.run, &sample.revision, &sample.sampled, &sample.failed,
		&sample.diffError, &sample.detail, &product, &out.Generation, &handoff, &alert)
	if err != nil {
		return
	}
	at := boardTime(sample.sampled)
	details, bound := sample.bound(instance, out.RunID, out.Generation, out.Revision)
	if at != nil && bound && boardSampleCurrent(now, *at, settled) {
		if alert != nil && running && details.StallReady && details.Execution == "quiet" &&
			details.Interval > 0 && details.Interval <= 3600 && !sample.diffUnavailable() {
			expires := at.Add(time.Duration(2 * details.Interval * float64(time.Second)))
			if !now.After(expires) {
				out.Stall = &ports.StallObservation{AlertID: *alert, ObservedAt: *at, ExpiresAt: expires}
			}
		}
		if sample.diffUnavailable() && boardSampleCurrent(now, *at, false) {
			out.DiffUnavailableAt = at
		}
		if activity, worker := details.activity(running, settled); activity != "" {
			out.RunActive = activity != "exited"
			if settled && activity == "exited" {
				activity = execution.BoardSettledExitActivity
			}
			out.ActiveWorkerAt = at
			out.Activity = activity
			out.ActiveWorker = worker
		}
	}
	out.Stage = boardExecutionStage(out.Stage)
	if changed != nil && out.Stage != "" {
		at := record.Time(*changed)
		out.StageSince = &at
	}
	return
}

func boardStage(doc ports.JSONDocument) string {
	stage := record.Get[string](record.Get[record.Object](record.Object{"raw": doc}, "raw"), "stage_id")
	return boardExecutionStage(stage)
}

func boardExecutionStage(stage string) string {
	switch stage {
	case "implement", "review_rework", "verification_repair", "verify", "review", "host_finalization":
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
	p := boardBoundProduct(t, sample.RunID)
	if p == nil {
		return nil
	}
	proof := ports.BoardVerifiedProduct{ID: p.ID}
	if p.InputSHA256 != nil {
		proof.InputSHA = *p.InputSHA256
	}
	if sample.Generation != nil {
		if t.Worktree == nil {
			return nil
		}
		var manifest sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.input_digest') FROM events
			WHERE task_id=? AND kind='dependency_manifest' AND json_extract(detail_json,'$.generation')=?
				AND json_extract(detail_json,'$.version')=1
				AND json_extract(detail_json,'$.spec_sha256')=? AND json_extract(detail_json,'$.worktree')=?
				AND json_extract(detail_json,'$.repo_key')=? AND json_extract(detail_json,'$.repo_root')=?
				AND json_extract(detail_json,'$.producer') IN ('parent_admission','parent_readmission')
			ORDER BY id DESC LIMIT 1`, sample.TaskID, sample.Generation, t.Spec.Digest, t.Worktree.Path,
			t.Summary.Task.Repository.Key, t.Summary.Task.Repository.Root).Scan(&manifest)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (!manifest.Valid || manifest.String == "") {
			return nil
		}
		if err != nil {
			return err
		}
		proof.ManifestSHA = ports.SHA256(manifest.String)
	}
	row := boardLocalRow{taskRow: t, manifest: boardManifest{Input: proof.ManifestSHA}}
	var check, review *string
	if err := tx.QueryRowContext(ctx, "SELECT "+boardCheckSQL+","+boardReviewSQL+`
		FROM tasks t JOIN runs r ON r.id=t.active_run_id AND r.task_id=t.id WHERE t.id=? AND r.id=?`,
		sample.TaskID, sample.RunID).Scan(&check, &review); err != nil {
		return err
	}
	if check != nil {
		row.check, err = record.Decode[boardCheck](*check)
		if err != nil {
			return err
		}
	}
	if review != nil {
		row.review, err = record.Decode[boardReview](*review)
		if err != nil {
			return err
		}
		if err := s.verifyBoardPanel(ctx, tx, &row); err != nil {
			return err
		}
	}
	f := ports.ExecutionPhaseFacts{
		ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: sample.ExecutionBinding, ProductID: proof.ID, InputSHA: proof.InputSHA},
		Kind:                    t.Summary.Task.Kind, Technical: execution.ExecutionTechnicalContract(t.Spec),
	}
	if sample.Generation != nil {
		f.InputSHA = proof.ManifestSHA
	}
	row.applyChecks(&f)
	row.applyReview(&f)
	proof.ChecksPassedAt = f.ChecksPassedAt
	if f.Technical.ReviewPassed != nil {
		proof.ReviewerSHA = t.Reviewer.Digest
	}
	if proof.ChecksPassedAt != nil || proof.ReviewerSHA != "" {
		sample.Product = &proof
	}
	return nil
}
