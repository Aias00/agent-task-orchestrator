package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// SeedCurrentBudget couples the source cursor check, evidence replay and
// the first standalone group to a single execution-authority transaction.
// Distributed imports instead consume the execution host's sealed inventory.
func (s *Local) SeedCurrentBudget(ctx context.Context, h ports.BudgetHead, expected StallVersion) (out ports.BudgetSnapshot, err error) {
	if h.Location.Site.Authority != ports.LocalAuthority || h.Location.Key.Parent != "" {
		return out, record.Error(ports.ErrBindingChanged)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		history, err := s.budgetHistory(ctx, tx, h, expected)
		if err != nil {
			return err
		}
		q := BudgetQuery(ctx, tx)
		q.Workflow = new(bool)
		out, err = q.SeedBudget(history)
		return err
	})
	if err != nil {
		return ports.BudgetSnapshot{}, err
	}
	return out, nil
}

type nativeBudgetRow struct {
	id                ports.EventID
	kind, detail      string
	delivery, request sql.NullString
	recovered         *ports.BudgetEvent
}

// ReadBudgetHistory performs the evidence-side import before the first group
// exists. The input is a sealed head and an expected authority cursor, never
// stage counters or a caller-selected list of runs.
func (s *Local) ReadBudgetHistory(ctx context.Context, head ports.BudgetHead, expected StallVersion) (out ports.BudgetHistory, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var loadErr error
		out, loadErr = s.budgetHistory(ctx, tx, head, expected)
		return loadErr
	})
	if err != nil {
		return ports.BudgetHistory{}, err
	}
	return
}

func (s *Local) budgetHistory(ctx context.Context, tx *sql.Tx, head ports.BudgetHead, expected StallVersion) (ports.BudgetHistory, error) {
	var h ports.BudgetHistory
	loc := head.Location
	if !task.ValidBudgetHead(head) || loc.Site.Instance != s.instance {
		return h, record.Error(ports.ErrBindingChanged)
	}
	row, err := s.task(ctx, tx, loc.Local)
	if err != nil {
		return h, err
	}
	if loc.Key.Parent != "" {
		native, err := watchdogBinding(ctx, tx, row)
		if err != nil {
			return h, err
		}
		if native.ParentID == nil || *native.ParentID != loc.Key.Parent || native.ChildName != loc.Key.Child || native.Generation == nil || *native.Generation != loc.Key.Generation {
			return h, record.Error(ports.ErrBindingChanged)
		}
	}
	cursor, err := stallVersion(ctx, tx, row)
	if err != nil {
		return h, err
	}
	if !reflect.DeepEqual(cursor, expected) || cursor.Run == nil || row.Spec.Digest != head.Contract ||
		(cursor.Generation == nil) != (loc.Key.Parent == "") || cursor.Generation != nil && *cursor.Generation != loc.Key.Generation {
		return h, record.Error(ports.ErrBindingChanged)
	}
	if err = s.idle(ctx, tx, row); err != nil {
		return h, err
	}
	h.Source = head
	h.Policy, err = task.SuccessorBudgetPolicy(row.Spec, row.Reviewer)
	if err != nil {
		return h, err
	}
	limits, err := task.EvidenceDigest("budget_policy/v1", h.Policy)
	if err != nil {
		return h, err
	}
	runs, err := readRows(ctx, tx, func(r scanner) (ports.RunRecord, error) {
		return scanRun(r, row)
	}, "SELECT "+runColumns+" FROM runs WHERE task_id=? ORDER BY rowid", loc.Local)
	if err != nil {
		return h, err
	}
	if len(runs) == 0 || runs[len(runs)-1].Binding.RunID != *cursor.Run {
		return h, record.Error(ports.ErrInvalidEvidence)
	}
	if err = readRunListEvidence(ctx, tx, loc.Local, runs); err != nil {
		return h, err
	}
	var grant int

	for i, r := range runs {
		if r.Preparation == nil || r.State != ports.RunSettled || r.Child != nil || r.FinishedAt == nil || r.Outcome == nil || r.Launch == nil ||
			!r.Launch.Claimed && !provenNoLaunch(r) {
			return h, record.Error(ports.ErrInvalidEvidence)
		}
		frozen := row.Spec
		effective := h.Policy
		var archive *archivedExecution
		if !record.Equal(r.Preparation.Generation, cursor.Generation) {
			if cursor.Generation == nil || r.Preparation.Generation == nil || *r.Preparation.Generation >= *cursor.Generation ||
				r.Preparation.Admission != nil {
				return h, record.Error(ports.ErrBindingChanged)
			}
			prior, err := s.historicContract(ctx, tx, loc, *r.Preparation.Generation)
			if err != nil {
				return h, err
			}
			frozen, err = contract.ReadFrozenTask(prior.Document, prior.Spec, row.Spec.Repo, "")
			if err != nil {
				return h, err
			}
			effective, err = task.SuccessorBudgetPolicy(frozen, prior.Reviewer)
			if err != nil || effective.MaxAttempts != h.Policy.MaxAttempts || effective.Verification != h.Policy.Verification ||
				effective.ReviewLimit != h.Policy.ReviewLimit || !reflect.DeepEqual(effective.Members, h.Policy.Members) || effective.CrossReview != h.Policy.CrossReview {
				return h, record.Error(ports.ErrBindingChanged)
			}
			archive = &prior
		}
		if r.Launch.Intent.Spec != frozen.Digest {
			return h, record.Error(ports.ErrInvalidEvidence)
		}
		replay, err := s.budgetRunHistory(ctx, tx, r, head, limits, frozen, effective, archive)
		if err != nil {
			return h, err
		}
		if archive != nil {
			replay.Prior = &ports.ArchivedBudgetPolicy{Generation: archive.Generation, Contract: frozen.Digest, Reviewer: effective.Reviewer, SingleFormat: effective.SingleFormat}
		}
		// Native approval application must agree with the original answer,
		// even if a crash left the preparation without a later verdict.
		if r.Preparation.ReviewBudget != 0 && (r.Preparation.ReviewBudget != grant || replay.Events[0].Run.VerificationOnly) {
			return h, record.Error(ports.ErrInvalidEvidence)
		}
		if !replay.Events[0].Run.VerificationOnly {
			grant = 0
		}
		for _, ev := range replay.Events {
			if ev.Grant != nil {
				grant, err = task.ReviewBudget(ev.Grant.Answer)
				if err != nil {
					return h, err
				}
			}
		}
		// Scan through the sealed cursor as well as the intervals between runs.
		// An approved repair can be the final observation before takeover.
		if loc.Key.Parent == "" {
			var upper ports.EventID
			if i+1 < len(runs) {
				err = tx.QueryRowContext(ctx, "SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared'", loc.Local, runs[i+1].Binding.RunID).Scan(&upper)
				if err != nil {
					return h, err
				}
			}
			if err = readStandaloneRepairs(ctx, tx, loc, &replay, upper); err != nil {
				return h, err
			}
		}
		h.Runs = append(h.Runs, replay)
	}
	var gaps bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e LEFT JOIN runs r ON r.id=e.run_id AND r.task_id=e.task_id
        WHERE e.task_id=? AND e.run_id IS NOT NULL AND r.id IS NULL) OR
        EXISTS(SELECT 1 FROM budget_delivery d LEFT JOIN events e ON e.task_id=d.local_task AND (e.run_id=d.run_id OR e.run_id IS NULL AND e.kind='task_input_stored' AND json_extract(d.request,'$.Step')='repair_order') AND e.id=d.event_id
        WHERE d.local_task=? AND (e.id IS NULL OR d.instance<>?))`, loc.Local, loc.Local, s.instance).Scan(&gaps); err != nil {
		return h, err
	}
	if gaps {
		return h, record.Error(ports.ErrInvalidEvidence)
	}
	h.Digest, err = task.EvidenceDigest("budget_history/v1", []any{h.Source, h.Policy, h.Runs})
	if err != nil {
		return h, err
	}
	return h, task.CheckBudgetHistory(h)
}

func readStandaloneRepairs(ctx context.Context, tx *sql.Tx, loc ports.ExecutionLocation, r *ports.BudgetRunHistory, until ports.EventID) error {
	rows, err := tx.QueryContext(ctx, `SELECT i.id,i.detail_json FROM events i WHERE i.task_id=? AND i.run_id IS NULL
       AND i.kind='task_input_stored' AND i.id>? AND (?=0 OR i.id<?)
       AND json_type(i.detail_json,'$.repair_source')='object'
       AND json_extract(i.detail_json,'$.repair_source.generation') IS NULL
       AND json_extract(i.detail_json,'$.repair_source.final') IS NULL
       ORDER BY i.id`, loc.Local, r.Settled, until, until)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id ports.EventID
		var raw string
		if err = rows.Scan(&id, &raw); err != nil {
			return err
		}
		item, err := record.DecodeInput(raw)
		if err != nil || item.Repair == nil || item.TaskID != loc.Key.Task || record.VerifyInput(contract.Codec{}, item, item.TaskID, item.Revision) != nil {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var linked bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reviews WHERE task_id=? AND run_id=? AND product_id=?)`, loc.Local, r.Run, item.Repair.Product).Scan(&linked); err != nil {
			return err
		}
		proof, err := task.EvidenceDigest("budget_native/v1", []any{loc, r.Run, id, "task_input_stored", ports.JSONDocument(raw)})
		ev := ports.BudgetEvent{Run: r.Events[0].Run, Step: ports.BudgetNewReview, Receipt: id, Evidence: proof, Repair: item.Repair}
		if err != nil || !linked || !task.BudgetEventValid(ev) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		r.Events = append(r.Events, ev)
	}
	return rows.Err()
}

// budgetRunHistory joins the complete native inventory, without the display
// page bound. A source without a durable classification cannot be guessed
// from status=failed, a missing verdict, or a zeroed settlement stage.
func (s *Local) budgetRunHistory(ctx context.Context, tx *sql.Tx, run ports.RunRecord, head ports.BudgetHead, limits ports.SHA256, spec ports.FrozenSpec, policy ports.BudgetPolicy, archive *archivedExecution) (ports.BudgetRunHistory, error) {
	r := ports.BudgetRunHistory{Run: run.Binding.RunID, Spec: head.Contract, Limits: limits}
	loc := head.Location
	rows, err := readRows(ctx, tx, func(s scanner) (v nativeBudgetRow, err error) {
		err = s.Scan(&v.id, &v.kind, &v.detail, &v.delivery, &v.request)
		return
	}, `SELECT e.id,e.kind,e.detail_json,d.delivery_key,d.request_sha FROM events e
        LEFT JOIN budget_delivery d ON d.event_id=e.id AND d.local_task=e.task_id AND d.instance=? AND d.run_id=e.run_id
        WHERE e.task_id=? AND e.run_id=? ORDER BY e.id`, s.instance, loc.Local, r.Run)
	if err != nil {
		return r, err
	}
	// Imports project the proven old actions into the logical group. The
	// archived contract, phase and reviewer remain part of the source digest.
	if err = s.legacyBudgetEvidence(ctx, tx, run, head, rows, policy); err != nil {
		return r, err
	}
	r.Stage, err = task.EvidenceDigest("budget_native_stage/v1", []any{run.Kind, run.Preparation, run.Outcome, run.Reason, run.Stage, run.Launch.Intent.Spec, policy})
	if err != nil {
		return r, err
	}
	r.Settled, err = settlementProof(ctx, tx, run, ports.TaskState(*run.Outcome))
	if err != nil {
		return r, err
	}
	var inventory []any
	var reviews, approvals int
	for _, native := range rows {
		inventory = append(inventory, []any{native.id, native.kind, record.Digest([]byte(native.detail))})
		var e ports.BudgetEvent
		if native.recovered != nil {
			e = *native.recovered
			r.Events = append(r.Events, e)
		} else if native.delivery.Valid {
			saved, err := s.budgetDelivery(ctx, tx, ports.SHA256(native.delivery.String), ports.SHA256(native.request.String))
			if err != nil {
				return r, err
			}
			e = saved.Event
			proof, err := task.EvidenceDigest("budget_native/v1", []any{loc, r.Run, native.id, native.kind, ports.JSONDocument(native.detail)})
			if err != nil || proof != e.Evidence || e.Run.Head != head || e.Receipt != native.id || e.Run.Run != r.Run ||
				e.Run.Kind != run.Kind || e.Run.VerificationOnly != (run.Kind == ports.RunRecheck || run.Preparation.VerificationOnly || run.Preparation.ChecksOnly) {
				return r, record.Error(ports.ErrBindingChanged)
			}
			r.Events = append(r.Events, e)
		}
		switch native.kind {
		case "run_prepared":
			if r.Prepared != 0 || e.Step != ports.BudgetPrepare {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
			r.Prepared = native.id
		case "guardrail_violation":
			if e.Step == "" && !native.delivery.Valid {
				continue
			}
			if e.Step != ports.BudgetReserve || e.Action.Stage != ports.BudgetGuardrail {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		case "review_group_interrupted", "review_failed":
			if e.Step != "" && (e.Step != ports.BudgetSettle || e.Result == nil || e.Result.Effect != ports.EffectRejected) {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		case "worker_dispatch_open", "review_round", "review_dispatch_open":
			if e.Step != ports.BudgetReserve || string(e.Action.Stage) != native.kind {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		case "verification_dispatch_open":
			if !native.delivery.Valid && e.Step == "" {
				var intent record.Object
				if json.Unmarshal([]byte(native.detail), &intent) != nil || record.Get[string](intent, "source") != "reviewer" {
					return r, record.Error(ports.ErrInvalidEvidence)
				}
				continue
			}
			if native.recovered != nil {
				if e.Step != "" && (e.Step != ports.BudgetReserve || e.Action.Stage != ports.BudgetChecks && e.Action.Stage != ports.BudgetReview) {
					return r, record.Error(ports.ErrInvalidEvidence)
				}
				continue
			}
			if e.Step != ports.BudgetReserve || e.Action.Stage != ports.BudgetChecks && e.Action.Stage != ports.BudgetReviewCall {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		case ports.VerificationRecheckEvent:
			if e.Step != ports.BudgetRecheck || e.Recheck == nil || e.Recheck.Event != native.id || e.Recheck.Run != run.Binding.RunID {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		case "worker_finished", "checks_finished", ports.VerificationDispositionEvent, "review_result_recorded":
			if native.kind == "worker_finished" && e.Step == "" && !native.delivery.Valid {
				// legacyBudgetEvidence has already paired the negative effect
				// with its matching informational completion.
				continue
			}

			if err = s.validateBudgetOutcome(ctx, tx, r.Run, loc.Local, native, e, spec, policy); err != nil {
				return r, err
			}
			if native.kind == "review_result_recorded" {
				reviews++
			}
		case "question_answered":
			var id ports.RequestID
			if err = tx.QueryRowContext(ctx, "SELECT json_extract(detail_json,'$.request_id') FROM events WHERE id=?", native.id).Scan(&id); err != nil {
				return r, err
			}
			q, err := question(ctx, tx, id)
			if err != nil {
				return r, err
			}
			if q.Kind != ports.ReviewBudgetQuestion {
				if e.Grant != nil {
					return r, record.Error(ports.ErrInvalidEvidence)
				}
				continue
			}
			if err = checkApproval(ctx, tx, q, e, archive); err != nil {
				return r, err
			}
			approvals++
		}
	}
	var verdicts, answers int
	err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM reviews WHERE task_id=? AND run_id=?),
        (SELECT count(*) FROM questions q JOIN events e ON q.task_id=e.task_id AND q.id=json_extract(e.detail_json,'$.request_id')
            AND e.kind='question_opened' WHERE q.task_id=? AND e.run_id=? AND q.kind=? AND q.answered_at IS NOT NULL)`,
		loc.Local, r.Run, loc.Local, r.Run, ports.ReviewBudgetQuestion).Scan(&verdicts, &answers)
	if err != nil {
		return r, err
	}
	if verdicts != reviews || answers != approvals {
		return r, record.Error(ports.ErrInvalidEvidence)
	}
	r.Receipts, err = task.EvidenceDigest("budget_native_inventory/v1", inventory)
	return r, err
}

func approvalDigest(q ports.Question) (ports.SHA256, error) {
	return task.EvidenceDigest("successor_approval/v1", []any{q.TaskID, q.RunID, q.ID, q.Occurrence, q.Decision, q.Answer, q.AnswerRequestSHA256})
}

func sealReviewApprovals(ctx context.Context, tx *sql.Tx, id ports.TaskID) (map[ports.RequestID]ports.SHA256, error) {
	qs, err := readRows(ctx, tx, scanQuestion, "SELECT "+questionFields+" FROM questions WHERE task_id=? AND kind=? AND state='answered'", id, ports.ReviewBudgetQuestion)
	if err != nil {
		return nil, err
	}
	out := make(map[ports.RequestID]ports.SHA256, len(qs))
	for _, q := range qs {
		out[q.ID], err = approvalDigest(q)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func checkApproval(ctx context.Context, tx *sql.Tx, q ports.Question, e ports.BudgetEvent, archive *archivedExecution) error {
	var generation *ports.Generation
	authorized := q.State == "answered"
	if archive != nil {
		key, err := approvalDigest(q)
		if err != nil {
			return err
		}
		authorized = q.State == "superseded" && archive.Approvals[q.ID] == key
		generation = &archive.Generation
	} else if e.Run.Head.Location.Key.Parent != "" {
		generation = &e.Run.Head.Location.Key.Generation
	}
	g := e.Grant
	if g == nil || q.Kind != ports.ReviewBudgetQuestion || q.ID != g.Question || !authorized || q.Answer == nil ||
		*q.Answer != g.Answer || q.RunID == nil || *q.RunID != e.Run.Run || q.Decision == nil || q.Decision.Actor == "" ||
		q.Decision.Actor != g.Actor || q.Decision.Occurrence.RunID == nil || *q.Decision.Occurrence.RunID != e.Run.Run ||
		q.Occurrence == nil || !reflect.DeepEqual(*q.Occurrence, q.Decision.Occurrence) || q.Decision.Occurrence.QuestionID != q.ID || q.Decision.Occurrence.TaskID != q.TaskID ||
		q.Decision.Occurrence.ProductID != "" && q.Decision.Occurrence.ProductID != g.Product || !record.Equal(q.Decision.Occurrence.Generation, generation) ||
		q.Decision.State != "recorded" || !task.BudgetEventValid(e) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	// Native question occurrences bind run and input. Product is retained
	// by the final review row, not always duplicated in the occurrence.
	// Resolve it at the opening event rather than using tasks.product_json,
	// which a later resume can replace.
	var linked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events o JOIN events a ON a.task_id=o.task_id AND a.id=? AND
        a.kind='question_answered' AND a.id>o.id AND json_extract(a.detail_json,'$.request_id')=?
        JOIN events v ON v.task_id=o.task_id AND v.run_id=? AND v.id=? AND v.kind='review_result_recorded' AND v.id<o.id
        WHERE o.task_id=? AND o.run_id=? AND o.kind='question_opened' AND json_extract(o.detail_json,'$.request_id')=?
        AND json_extract(o.detail_json,'$.kind')=? AND json_extract(v.detail_json,'$.product_id')=?
        AND json_extract(v.detail_json,'$.verdict')='request_changes'
        AND NOT EXISTS(SELECT 1 FROM events f WHERE f.task_id=v.task_id AND f.id>v.id AND f.id<a.id AND f.kind='review_result_recorded'))`,
		g.AnswerEvent, q.ID, g.VerdictRun, g.LastVerdict, q.TaskID, *q.RunID, q.ID, q.Kind, g.Product).Scan(&linked)
	if err != nil {
		return err
	}
	if !linked {
		return record.Error(ports.ErrInvalidEvidence)
	}
	_, err = task.ReviewBudget(g.Answer)
	return err
}

func (s *Local) validateBudgetOutcome(ctx context.Context, tx *sql.Tx, run ports.RunID, id ports.TaskID, row nativeBudgetRow, e ports.BudgetEvent, spec ports.FrozenSpec, policy ports.BudgetPolicy) error {
	if row.kind == "checks_finished" && !row.delivery.Valid {
		batch, err := s.readNativeCheckBatch(ctx, tx, spec, id, run, row.id)
		if err != nil {
			return err
		}
		if batch == nil || batch.dispatch.ID <= 0 || batch.dispatch.ID >= row.id {
			return record.Error(ports.ErrInvalidEvidence)
		}
		return nil
	}
	if row.recovered == nil && !row.delivery.Valid || !task.BudgetEventValid(e) {
		return record.Error(ports.ErrInvalidEvidence)
	}
	var doc record.Object
	if json.Unmarshal([]byte(row.detail), &doc) != nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	switch row.kind {
	case "worker_finished":
		if e.Result == nil || e.Result.Worker != record.Get[ports.WorkerStatus](doc, "status") ||
			e.Result.WorkerError == "" && e.Result.Worker == ports.WorkerFailed && !record.Get[bool](doc, "reported") ||
			e.Result.Effect == ports.EffectUnknown || record.Get[ports.EventID](doc, "dispatch_id") <= 0 {
			return record.Error(ports.ErrInvalidEvidence)
		}
	case "checks_finished":
		batch, err := s.readNativeCheckBatch(ctx, tx, spec, id, run, row.id)
		if err != nil {
			return err
		}
		if batch == nil || batch.dispatch.ID != record.Get[ports.EventID](doc, "dispatch_id") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if e.Result == nil && e.Step != ports.BudgetIssue || e.Result != nil && (e.Result.Checks == nil || e.Result.Checks.Passed != record.Get[bool](doc, "passed") ||
			!record.Equal(e.Result.Checks.Failure, record.Get[*ports.ErrorCode](doc, "failure"))) {
			return record.Error(ports.ErrInvalidEvidence)
		}
	case ports.VerificationDispositionEvent:
		d, err := record.Decode[ports.VerificationDisposition](row.detail)
		if err != nil || d.Run != run || d.Attempt < 1 || len(d.Issues) == 0 || d.Policy != policy.Verification || e.Result == nil || e.Result.Checks == nil ||
			e.Result.Checks.Failure == nil && !reflect.DeepEqual(e.Result.Checks.Issues, d.Issues) ||
			e.Result.Checks.Failure != nil && (len(d.Issues) != 1 || d.Issues[0].Code != *e.Result.Checks.Failure || d.RepairAuthorized) {
			return record.Error(ports.ErrInvalidEvidence)
		}
	case "review_result_recorded":
		if e.Result == nil || e.Result.ReviewID <= 0 || e.Result.Verdict != record.Get[string](doc, "verdict") ||
			record.Get[int64](doc, "review_id") != 0 && e.Result.ReviewID != record.Get[int64](doc, "review_id") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var material string
		err := tx.QueryRowContext(ctx, `SELECT verdict_json FROM reviews WHERE task_id=? AND run_id=? AND id=? AND product_id=?
            AND round=? AND verdict=? AND reviewer_sha256=?`, id, run, e.Result.ReviewID, record.Get[string](doc, "product_id"),
			record.Get[int](doc, "round"), e.Result.Verdict, policy.Reviewer).Scan(&material)
		if err != nil {
			return err
		}
		verdict, err := decodeVerdict(&material)
		if err != nil || verdict == nil || verdict.Verdict != e.Result.Verdict {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	return nil
}

// An observed STOP is a barrier after the original result, not an edit to it.
// Unclaimed launches are safe only with a durable negative launch receipt.
func provenNoLaunch(r ports.RunRecord) bool {
	return r.State == ports.RunSettled && r.Launch != nil && !r.Launch.Claimed &&
		r.Launch.Receipt.State == ports.EffectNotIssued && r.Launch.Receipt.Process == nil &&
		r.Executor == nil && r.Child == nil && r.Outcome != nil && *r.Outcome == "failed" &&
		r.Reason != nil && *r.Reason == ports.ErrLaunchFailed
}

func settlementProof(ctx context.Context, tx *sql.Tx, r ports.RunRecord, state ports.TaskState) (ports.EventID, error) {
	if r.State != ports.RunSettled || r.Outcome == nil || r.FinishedAt == nil || r.Child != nil || r.Reason != nil && *r.Reason == ports.ErrExecutionUnknown {
		return 0, record.Error(ports.ErrExecutionUnknown)
	}
	id, run := r.Binding.Task.ID, r.Binding.RunID
	var last ports.EventID
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM events WHERE task_id=? AND run_id=? AND (
		(kind='run_settled' AND json_extract(detail_json,'$.outcome')=?) OR
		(kind='stop_observed' AND json_extract(detail_json,'$.state')='stopped' AND ?='stopped') OR
		(kind='run_launch_settled' AND json_extract(detail_json,'$.State')=? AND ?))`,
		id, run, *r.Outcome, state, ports.EffectNotIssued, provenNoLaunch(r)).Scan(&last); err != nil {
		return 0, err
	}
	if last < 1 {
		return 0, record.Error(ports.ErrInvalidEvidence)
	}
	if state == "stopped" && *r.Outcome != "stopped" && !provenNoLaunch(r) {
		var observed bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND id=? AND kind='stop_observed' AND json_extract(detail_json,'$.state')='stopped')", id, run, last).Scan(&observed); err != nil {
			return 0, err
		}
		if !observed {
			return 0, record.Error(ports.ErrInvalidEvidence)
		}
	}
	return last, nil
}
