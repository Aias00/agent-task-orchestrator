package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// StallSnapshot contains no live worktree observations. Artifact digests read
// here are immutable references and may be resolved after the transaction.
type StallSnapshot struct {
	Execution        *ports.RunRecord
	ChecksOnly       bool
	ProducerDispatch ports.EventID
	ProducerAttempt  ports.Attempt
	Rechecks         []ports.RunID
	Facts            task.StallFacts
	Objective        string
	Diffs            []ports.AttemptDiff
	Checks           []task.StallCheck
	Version          StallVersion
	Source           ports.InstanceID
}

func (s *Local) StallInspector() ports.ProcessInspector { return s.inspector }

type StallVersion struct {
	Revision   ports.Revision
	Latest     ports.EventID
	Run        *ports.RunID
	Generation *ports.Generation
}

func stallVersion(ctx context.Context, tx *sql.Tx, t taskRow) (StallVersion, error) {
	b, err := watchdogBinding(ctx, tx, t)
	if err != nil {
		return StallVersion{}, err
	}
	v := StallVersion{Revision: t.Revision, Run: t.active, Generation: b.Generation}
	err = tx.QueryRowContext(ctx, "SELECT coalesce(max(id),0) FROM events WHERE task_id=?", b.ID).Scan(&v.Latest)
	return v, err
}

func (s *Local) CheckStallVersion(ctx context.Context, id ports.TaskID, want StallVersion) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		v, err := stallVersion(ctx, tx, t)
		if err != nil {
			return err
		}
		if v.Revision != want.Revision || v.Latest != want.Latest || !record.Equal(v.Run, want.Run) || !record.Equal(v.Generation, want.Generation) {
			return record.Error(ports.ErrBindingChanged)
		}
		return nil
	})
}

func (s *Local) ReadStallSnapshot(ctx context.Context, target ports.TaskBinding, selected *ports.RunID) (out StallSnapshot, err error) {
	out.Source = s.instance
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, target.ID)
		if err != nil {
			return err
		}
		out.Version, err = stallVersion(ctx, tx, t)
		if err != nil {
			return err
		}
		repo := t.Summary.Task.Repository
		if repo.Key != target.Repository.Key || repo.Root != target.Repository.Root || !record.Equal(out.Version.Generation, target.Generation) {
			return record.Error(ports.ErrBindingChanged)
		}
		f := &out.Facts
		f.Binding = task.StallBinding{Task: target.RootID(), Generation: target.Generation, Revision: &t.Revision, Base: t.Spec.Base}
		if target.ParentID != nil {
			f.Binding.Child = target.ID
		}
		f.Policy = t.Spec.Contract.VerificationPolicy.Effective()
		f.State = t.Summary.State
		f.StopRequested = t.Stop && f.State != "stopped" && f.State != "completed"
		if t.Summary.Blocker != nil {
			f.Reason = *t.Summary.Blocker
		}
		out.Objective = t.Spec.Contract.Objective
		if selected == nil {
			selected = t.active
		}
		if selected == nil {
			f.Binding.Undispatched = target.ParentID != nil
			if err := out.question(ctx, tx, target.ID); err != nil {
				out.gap("question", "pending_decision_unavailable", true, nil)
			}
			return nil
		}
		run, err := s.run(ctx, tx, t, *selected)
		if err != nil {
			return err
		}
		if target.Generation != nil && (run.Preparation == nil || !record.Equal(run.Preparation.Generation, target.Generation)) {
			return record.Error(ports.ErrBindingChanged)
		}
		f.Binding.Run = *selected
		f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: f.Binding, Source: "run_record", Instance: out.Source})
		f.Historical = !record.Equal(t.active, selected)
		if f.Historical {
			f.StopRequested = false
			f.State = ports.TaskState(run.State)
			if run.Outcome != nil {
				f.State = ports.TaskState(*run.Outcome)
			}
			f.Reason = ""
			if run.Reason != nil {
				f.Reason = *run.Reason
			}
			// Historical budgets and verification policy are never borrowed from
			// the current task. A bound decision can still supply its own policy.
			f.Policy = ""
			out.gap("retry", "historical_stage_unavailable", false, nil)
		} else {
			out.Execution = &run
			out.stage(t, run)
			if err := out.question(ctx, tx, target.ID); err != nil {
				out.gap("question", "pending_decision_unavailable", true, nil)
			}
		}
		if mode := run.Preparation; mode != nil {
			f.VerificationOnly = mode.VerificationOnly || mode.ChecksOnly
			out.ChecksOnly = mode.ChecksOnly
			f.Continuation = mode.ReviewContinuation
		}
		if run.Kind == ports.RunRecheck {
			f.VerificationOnly = true
		}
		var producer ports.RunID
		if f.VerificationOnly {
			producer = out.recheckOrigin(ctx, tx, t)
		} else if p := t.Product; p != nil && p.Run.RunID == *selected && (p.ProducingRun == "" || p.ProducingRun == *selected) && (p.ProducingAttempt == f.Binding.Attempt || f.Binding.Attempt == 0) {
			f.Binding.Product = p.ID
			f.Binding.Attempt = p.ProducingAttempt
			f.Binding.InputRevision, f.Binding.InputDigest = p.InputRevision, shaValue(p.InputSHA256)
		}
		if f.Continuation != nil && f.Continuation.RunID != *selected && !f.VerificationOnly {
			producer = f.Continuation.RunID
		}
		if err := s.stallHistory(ctx, tx, t, producer, &out); err != nil {
			return err
		}
		if err := out.executionFailure(ctx, tx, target.ID); err != nil {
			out.gap("execution", "worker_receipt_unavailable", false, nil)
		}

		if f.Binding.Product == "" && f.Binding.ProductStatus == "" {
			out.gap("product", "product_not_observed", false, nil)
		}
		if f.Binding.InputRevision == nil || f.Binding.InputDigest == "" {
			out.gap("binding", "input_identity_unavailable", f.Binding.Product != "", nil)
		}
		return nil
	})
	return
}

func shaValue(p *ports.SHA256) ports.SHA256 {
	if p == nil {
		return ""
	}
	return *p
}

func (out *StallSnapshot) gap(scope, reason string, critical bool, ref *task.StallEvidenceRef) {
	out.Facts.Missing = append(out.Facts.Missing, task.StallGap{Scope: scope, Reason: reason, Critical: critical, Ref: ref})
}

func (out *StallSnapshot) stage(t taskRow, r ports.RunRecord) {
	f := &out.Facts
	var stage struct {
		task.StallRetry
		Run     ports.RunID   `json:"run_id"`
		Stage   string        `json:"stage_id"`
		Attempt ports.Attempt `json:"turn"`
		Kind    string        `json:"repeated_kind"`
	}
	if len(r.Stage) == 0 || json.Unmarshal(r.Stage, &stage) != nil || stage.Run != f.Binding.Run {
		out.gap("retry", "stage_unavailable", false, nil)
		return
	}
	f.Stage, f.Retry, f.Binding.Attempt = stage.Stage, stage.StallRetry, stage.Attempt
	f.Retry.RepeatedKind = stage.Kind
	f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: f.Binding, Source: "execution_stage", Instance: out.Source})
	configured := t.Reviewer != nil
	f.Retry.ReviewApplicable = &configured
	if !configured {
		f.Retry.ReviewReworks, f.Retry.MaxReviewRounds = nil, nil
	}
}

func (out *StallSnapshot) question(ctx context.Context, tx *sql.Tx, id ports.TaskID) error {
	f := &out.Facts
	var q task.StallQuestion
	q.Ref = task.StallEvidenceRef{StallBinding: f.Binding, Source: "question_opened", Instance: out.Source}
	err := tx.QueryRowContext(ctx, `SELECT q.id,q.kind,e.run_id,e.id FROM questions q JOIN events e
      ON e.task_id=q.task_id AND e.kind='question_opened'
      AND json_extract(e.detail_json,'$.request_id')=q.id
      WHERE q.task_id=? AND q.state='open' AND (e.run_id=? OR ?='') ORDER BY e.id DESC LIMIT 1`, id, f.Binding.Run, f.Binding.Run).Scan(&q.ID, &q.Kind, &q.Ref.Run, &q.Ref.Event)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.Binding.Run == "" {
		f.Binding.PlannedRun = q.Ref.Run
	}
	f.Question = &q
	f.Refs = append(f.Refs, q.Ref)
	return nil
}

// Only the selected run and its explicitly referenced predecessors participate.
// A missing boundary breaks adjacency even if a later product happens to match.
func (s *Local) stallHistory(ctx context.Context, tx *sql.Tx, t taskRow, producer ports.RunID, out *StallSnapshot) error {
	f := &out.Facts
	id := t.Summary.Task.ID
	runs, links, err := s.stallRunLinks(ctx, tx, t, out, producer)
	if err != nil {
		return err
	}
	selectedRuns, err := json.Marshal(runs)
	if err != nil {
		return err
	}

	// Select by run before bounding the history. Newer, unrelated runs cannot
	// crowd a selected historical run out of the result.
	type dispatch struct {
		ID ports.EventID
		ports.AttemptSelector
		Revision *ports.Revision
		Digest   ports.SHA256
	}
	items, err := readRows(ctx, tx, func(s scanner) (d dispatch, e error) {
		e = s.Scan(&d.ID, &d.Run, &d.Attempt, &d.Revision, &d.Digest)
		return
	}, `SELECT id,run_id,json_extract(detail_json,'$.attempt'),json_extract(detail_json,'$.revision'),
    coalesce(json_extract(detail_json,'$.input_sha256'),'') FROM events WHERE task_id=? AND run_id IN (SELECT value FROM json_each(?))
    AND kind='worker_dispatch_open' ORDER BY id DESC LIMIT 101`, id, string(selectedRuns))
	if err != nil {
		out.gap("history", "dispatch_unreadable", true, nil)
		return s.stallVerification(ctx, tx, t, out)
	}
	if len(items) > 100 {
		out.gap("history", "dispatch_window_truncated", false, nil)
		items = items[:100]
	}
	var latestDispatch ports.EventID
	for _, item := range items {
		if item.Run == f.Binding.Run {
			latestDispatch = item.ID
			break
		}
	}
	slices.Reverse(items)
	// Record each predecessor only through the product named in its
	// successor's preparation. Later rounds of that predecessor are unrelated.
	pins := make(map[ports.RunID]ports.ProductID, len(links))
	pinEnds := make(map[ports.RunID]ports.EventID, len(links))
	for _, link := range links {
		pins[link.RunID] = link.ProductID
	}
	for _, item := range items {
		if item.Run == "" {
			continue
		}
		ref := task.StallEvidenceRef{StallBinding: task.StallBinding{Task: f.Binding.Task, Child: f.Binding.Child, Generation: f.Binding.Generation,
			Run: item.Run, Attempt: item.Attempt, Dispatch: item.ID, Base: t.Spec.Base, InputRevision: item.Revision, InputDigest: item.Digest}, Event: item.ID, Source: "worker_dispatch_open", Instance: out.Source}
		diff, e := readAttemptDiff(ctx, tx, id, item.AttemptSelector)
		switch {
		case e != nil || diff.Dispatch != item.ID || !record.Equal(diff.Generation, f.Binding.Generation) || diff.After != nil && diff.After.Base != t.Spec.Base:
			out.gap("attempts", "unverified_boundary", item.ID == latestDispatch && f.Binding.Product != "" && f.Binding.Attempt == item.Attempt, &ref)
			diff = ports.AttemptDiff{}
		case diff.After == nil:
			ref.ProductStatus = "unknown"
			if diff.Gap == "snapshot_pending" {
				ref.ProductStatus = "not_applicable"
			}
			out.gap("attempts", diff.Gap, false, &ref)
		default:
			ref.Product = diff.After.Product
			if item.Revision == nil || item.Digest == "" {
				out.gap("input", "dispatch_revision_missing", false, &ref)
			}
		}
		current := item.Run == f.Binding.Run
		if current {
			if item.ID == latestDispatch && item.Attempt > f.Binding.Attempt {
				f.Binding.Product = ""
				f.Binding.InputRevision = nil
				f.Binding.InputDigest = ""
			}
			if item.ID == latestDispatch && item.Attempt >= f.Binding.Attempt {
				if f.Binding.Product != "" && ref.Product != "" && f.Binding.Product != ref.Product {
					out.gap("product", "attempt_product_mismatch", true, &ref)
					continue
				}
				if f.Binding.InputRevision != nil && (!record.Equal(f.Binding.InputRevision, item.Revision) || f.Binding.InputDigest != item.Digest) {
					out.gap("input", "attempt_input_mismatch", true, &ref)
					continue
				}
				f.Binding.Attempt, f.Binding.Dispatch = item.Attempt, item.ID
				if f.Binding.Product != "" && ref.Product == "" {
					out.gap("binding", "product_boundary_missing", true, &ref)
				}
				if ref.Product != "" {
					f.Binding.Product = ref.Product
				} else if f.Binding.Product == "" {
					f.Binding.ProductStatus = ref.ProductStatus
				}
				f.Binding.InputRevision, f.Binding.InputDigest = item.Revision, item.Digest
			}
		} else if f.VerificationOnly {
			if item.Run != producer || out.ProducerDispatch != 0 && item.ID != out.ProducerDispatch || item.Attempt != out.ProducerAttempt || ref.Product == "" || ref.Product != f.Binding.Product ||
				f.Binding.InputRevision != nil && !record.Equal(item.Revision, f.Binding.InputRevision) || f.Binding.InputDigest != "" && item.Digest != f.Binding.InputDigest {
				continue
			}
		} else if product, ok := pins[item.Run]; !ok {
			continue
		} else if ref.Product == product {
			pinEnds[item.Run] = item.ID
		}
		round := task.StallRound{Ref: ref}
		if diff.Before != nil {
			round.Before = diff.Before.Tree
		}
		if ref.Product != "" {
			round.After = diff.After.Tree
		}
		if n := len(f.Rounds); n > 0 {
			prev := f.Rounds[n-1].Ref
			if prev.Run == item.Run {
				round.PreviousDispatch = prev.Dispatch
			}
		}
		if ref.Product != "" && diff.Gap == "" {
			out.Diffs = append(out.Diffs, diff)
		} else if ref.ProductStatus == "" {
			out.gap("diff", "snapshot_unavailable", false, &ref)
		}
		if current && item.ID == latestDispatch && item.Attempt < f.Binding.Attempt {
			out.gap("binding", "active_dispatch_missing", true, nil)
		}
		f.Rounds = append(f.Rounds, round)
	}
	if f.VerificationOnly {
		if len(f.Rounds) != 1 || producer == "" || out.recheckLinks(ctx, tx, id, f.Rounds[0].Ref) != nil {
			out.gap("binding", "producer_unconfirmed", true, nil)
			f.Rounds = nil
		} else {
			runs = append(runs, out.Rechecks...)
			selectedRuns, err = json.Marshal(runs)
			if err != nil {
				return err
			}
		}
	} else {
		activeChain := map[ports.RunID]bool{f.Binding.Run: true}
		for next := f.Binding.Run; links[next] != nil; {
			link := links[next]
			if pinEnds[link.RunID] == 0 {
				out.gap("history", "continuation_unconfirmed", false, nil)
				break
			}
			activeChain[link.RunID] = true
			next = link.RunID
		}
		f.Rounds = slices.DeleteFunc(f.Rounds, func(r task.StallRound) bool {
			return !activeChain[r.Ref.Run] || r.Ref.Run != f.Binding.Run && r.Ref.Dispatch > pinEnds[r.Ref.Run]
		})
		for i := 1; i < len(f.Rounds); i++ {
			prev, next := f.Rounds[i-1].Ref, &f.Rounds[i]
			link := links[next.Ref.Run]
			if prev.Run != next.Ref.Run && next.Ref.Attempt == 1 && link != nil && link.RunID == prev.Run && link.ProductID == prev.Product && prev.Dispatch < next.Ref.Dispatch {
				next.PreviousDispatch = prev.Dispatch
			}
		}
	}

	for _, r := range f.Rounds {
		f.Refs = append(f.Refs, r.Ref)
	}
	if n := len(f.Rounds); n > 0 {
		last := f.Rounds[n-1].Ref
		if last.Run == f.Binding.Run && last.Dispatch == f.Binding.Dispatch && last.Product != "" || f.VerificationOnly && last.Product == f.Binding.Product ||
			f.Binding.Dispatch == 0 && f.Continuation != nil && last.Run == f.Continuation.RunID && last.Product == f.Continuation.ProductID {
			// The worker binding has an adapter and model only. Keep its
			// dispatch as provenance without manufacturing an identity.
			f.Author = &task.StallParticipant{Ref: last}
		}
	} else if f.Binding.Attempt > 0 && !f.VerificationOnly {
		out.gap("attempts", "dispatch_not_retained", f.Binding.Product != "", nil)
	}
	if err := s.stallVerification(ctx, tx, t, out); err != nil {
		return err
	}

	if !f.VerificationOnly && f.Binding.Product != "" && f.Binding.Dispatch == 0 && f.Continuation == nil {
		out.gap("binding", "product_without_dispatch", true, nil)
	}
	if f.VerificationOnly && len(f.Rounds) == 0 {
		return nil
	}
	if err := out.verdicts(ctx, tx, t, string(selectedRuns), producer); err != nil {
		out.gap("review", "participants_unavailable", false, nil)
	}
	return nil
}

// stallRunLinks follows only persisted continuations. A recheck joins only
// its explicitly recorded producer, whose attempt is selected separately.
func (s *Local) stallRunLinks(ctx context.Context, tx *sql.Tx, t taskRow, out *StallSnapshot, producer ports.RunID) ([]ports.RunID, map[ports.RunID]*ports.ReviewContinuation, error) {
	f := &out.Facts
	links := make(map[ports.RunID]*ports.ReviewContinuation)
	runs := []ports.RunID{f.Binding.Run}
	next, continuation := f.Binding.Run, f.Continuation
	for producer != "" && producer != f.Binding.Run {
		if len(runs) >= 100 || slices.Contains(runs, producer) {
			out.gap("history", "continuation_limit_or_cycle", false, nil)
			break
		}
		prior, err := s.run(ctx, tx, t, producer)
		if err != nil || prior.Preparation == nil || !record.Equal(prior.Preparation.Generation, f.Binding.Generation) {
			out.gap("history", "predecessor_unavailable", false, nil)
			break
		}
		if prior.State != ports.RunSettled {
			return nil, nil, record.Error(ports.ErrBindingChanged)
		}
		runs = append(runs, producer)
		if f.VerificationOnly || continuation == nil {
			break
		}
		links[next] = continuation
		next, continuation = producer, prior.Preparation.ReviewContinuation
		if continuation == nil {
			break
		}
		producer = continuation.RunID
	}
	return runs, links, nil
}

func (out *StallSnapshot) verdicts(ctx context.Context, tx *sql.Tx, t taskRow, selectedRuns string, prior ports.RunID) error {
	f := &out.Facts
	id := t.Summary.Task.ID
	type receipt struct {
		ref task.StallEvidenceRef
		raw *string
	}
	rows, err := readRows(ctx, tx, func(s scanner) (r receipt, e error) {
		b := &r.ref
		b.Task, b.Child, b.Generation, b.Base = f.Binding.Task, f.Binding.Child, f.Binding.Generation, f.Binding.Base
		b.Source, b.Instance = "review_result_recorded", out.Source
		e = s.Scan(&b.Event, &b.Run, &b.Attempt, &b.Product, &b.Round, &b.Group, &r.raw)
		return
	}, `SELECT e.id,e.run_id,json_extract(e.detail_json,'$.attempt'),r.product_id,r.round,
        coalesce(g.id,0),r.verdict_json FROM events e JOIN reviews r ON r.task_id=e.task_id AND r.run_id=e.run_id
        AND r.product_id=json_extract(e.detail_json,'$.product_id') AND r.round=json_extract(e.detail_json,'$.round')
        AND r.verdict=json_extract(e.detail_json,'$.verdict')
        LEFT JOIN review_groups g ON g.id=json_extract(e.detail_json,'$.group_id') AND g.task_id=r.task_id
        AND g.run_id=r.run_id AND g.product_id=r.product_id AND g.round=r.round AND g.state='completed' AND g.config_sha256=r.reviewer_sha256 AND r.reviewer_kind='panel'
        WHERE e.task_id=? AND e.run_id IN (SELECT value FROM json_each(?)) AND e.kind='review_result_recorded'
        AND (r.id=json_extract(e.detail_json,'$.review_id') OR g.id IS NOT NULL)
        ORDER BY e.id DESC LIMIT 101`, id, selectedRuns)
	if err != nil {
		out.gap("review", "history_unreadable", false, nil)
		return nil
	}
	if len(rows) > 100 {
		out.gap("history", "review_window_truncated", false, nil)
		rows = rows[:100]
	}
	slices.Reverse(rows)
	for _, row := range rows {
		ref := row.ref
		v := task.StallReview{Ref: ref}
		for _, r := range f.Rounds {
			if r.Ref.Run == ref.Run && r.Ref.Attempt == ref.Attempt && r.Ref.Product == ref.Product && r.Ref.Dispatch < ref.Event ||
				f.VerificationOnly && (ref.Run == f.Binding.Run || slices.Contains(out.Rechecks, ref.Run)) && r.Ref.Run == prior && r.Ref.Product == ref.Product && r.Ref.Dispatch < ref.Event {
				v.Producer = r.Ref
				v.Ref.InputRevision, v.Ref.InputDigest = r.Ref.InputRevision, r.Ref.InputDigest
				if r.Ref.Run == ref.Run {
					v.Ref.Dispatch = r.Ref.Dispatch
				}
				break
			}
		}
		if v.Producer.Run == "" {
			out.gap("review", "unbound_receipt", false, nil)
			continue
		}
		verdict, err := decodeVerdict(row.raw)
		if err != nil || verdict == nil {
			out.gap("review", "invalid_verdict", false, &ref)
			continue
		}
		v.Complete = verdict.Verdict == "approve" || verdict.Verdict == "request_changes"
		for _, issue := range verdict.Findings {
			if issue.Severity == "blocker" {
				v.Blockers = append(v.Blockers, task.StallBlocker{File: issue.File, Category: issue.Category, Title: issue.Title})
			}
		}
		if verdict.Verdict == "request_changes" && len(v.Blockers) == 0 {
			v.Complete = false
		}
		f.Reviews = append(f.Reviews, v)
		f.Refs = append(f.Refs, v.Ref)
		if !f.Historical && ref.Run == f.Binding.Run && f.Binding.Product == ref.Product && f.Binding.Attempt == ref.Attempt && v.Complete && len(v.Blockers) > 0 && f.Reason == "REVIEW_CHANGES_REQUESTED" && f.Question == nil {
			out.gap("question", "review_budget_decision_missing", false, &ref)
		}
	}
	if err := out.panelParticipants(ctx, tx, id, selectedRuns, prior); err != nil {
		return err
	}
	if f.VerificationOnly && !slices.ContainsFunc(f.Reviews, func(v task.StallReview) bool { return v.Ref.Run == f.Binding.Run && v.Complete }) {
		if out.ChecksOnly && len(f.Reviews) > 0 {
			// Only settlement records the reuse of an approval. Preserve the
			// original review run, round and participants instead of inventing a verdict.
			last := f.Reviews[len(f.Reviews)-1]
			var event ports.EventID
			if last.Complete && len(last.Blockers) == 0 && tx.QueryRowContext(ctx, `SELECT e.id FROM events e
			 JOIN events v ON v.task_id=e.task_id AND v.id=? AND v.run_id=? AND v.kind='review_result_recorded'
			 WHERE e.task_id=? AND e.run_id=? AND e.kind='recheck_completed' AND e.id>v.id
			 AND json_extract(v.detail_json,'$.verdict')='approve'
			 AND json_extract(e.detail_json,'$.checks_only')=1 AND json_extract(e.detail_json,'$.passed')=1
			 AND json_extract(e.detail_json,'$.product_id')=?`, last.Ref.Event, last.Ref.Run, id, f.Binding.Run, f.Binding.Product).Scan(&event) == nil {
				f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: f.Binding, Event: event, Source: "recheck_completed", Instance: out.Source})
				return nil
			}
		}
		out.gap("review", "recheck_verdict_unavailable", false, nil)
	}
	return nil
}

type stallFailureReceipt struct {
	Attempt  ports.Attempt    `json:"attempt"`
	Product  ports.ProductID  `json:"product_id"`
	Input    *ports.Revision  `json:"input_revision"`
	Digest   ports.SHA256     `json:"input_sha256"`
	Dispatch ports.EventID    `json:"dispatch_id"`
	Passed   bool             `json:"passed"`
	Failed   []string         `json:"failed_criteria"`
	Failure  *ports.ErrorCode `json:"failure"`
	Rows     []int64          `json:"check_row_ids"`
}

// Use the latest decision *within the selected run*. The independent failure
// receipt supplies the product and input fence, never the disposition itself.
func (s *Local) stallVerification(ctx context.Context, tx *sql.Tx, t taskRow, out *StallSnapshot) error {
	f := &out.Facts
	b := &f.Binding
	id := t.Summary.Task.ID
	var kind, raw string
	var event ports.EventID
	err := tx.QueryRowContext(ctx, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id=?
        AND kind IN ('checks_finished','guardrail_violation') ORDER BY id DESC LIMIT 1`, id, b.Run).Scan(&event, &kind, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var receipt stallFailureReceipt
	if json.Unmarshal([]byte(raw), &receipt) != nil {
		out.gap("verification", "failure_unreadable", true, nil)
		return nil
	}
	if receipt.Attempt < b.Attempt || b.Dispatch > event {
		return nil
	}
	if receipt.Attempt < 1 || !contract.ValidProduct(receipt.Product) || receipt.Input == nil || !contract.ValidSHA(receipt.Digest) ||
		b.Attempt > 0 && receipt.Attempt != b.Attempt || b.Product != "" && receipt.Product != b.Product ||
		b.InputRevision != nil && (!record.Equal(receipt.Input, b.InputRevision) || b.InputDigest != receipt.Digest) {
		out.gap("verification", "failure_binding_mismatch", true, nil)
		return nil
	}
	failure := event
	if kind == "checks_finished" {
		var dispatch ports.EventID
		err = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='verification_dispatch_open' AND json_extract(detail_json,'$.source')='checks'
        AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.product_id')=? AND
        json_extract(detail_json,'$.input_revision')=? AND json_extract(detail_json,'$.input_sha256')=? ORDER BY id DESC LIMIT 1`,
			id, b.Run, receipt.Attempt, receipt.Product, *receipt.Input, receipt.Digest).Scan(&dispatch)
		if err != nil || dispatch != receipt.Dispatch || dispatch >= event {
			out.gap("verification", "check_dispatch_unconfirmed", true, nil)
			return nil
		}
		failure = dispatch
	}
	b.Attempt, b.Product, b.InputRevision, b.InputDigest = receipt.Attempt, receipt.Product, receipt.Input, receipt.Digest
	ref := task.StallEvidenceRef{StallBinding: *b, Event: event, Source: kind, Instance: out.Source}
	f.Refs = append(f.Refs, ref)
	if receipt.Passed && (len(receipt.Failed) > 0 || receipt.Failure != nil) {
		out.gap("checks", "conflicting_outcome", true, &ref)
		return nil
	}
	if receipt.Passed {
		return nil
	}
	f.FailureEvent = failure
	events, err := loadVerificationEvents(ctx, tx, id)
	if err != nil {
		out.gap("verification", "ledger_unreadable", true, &ref)
		return nil
	}
	for i := len(events) - 1; i >= 0; i-- {
		v := events[i].disposition
		if v.Event < 1 || v.Run != b.Run {
			continue
		}
		if v.Attempt < b.Attempt {
			break
		}
		if v.Attempt != b.Attempt || v.Product != b.Product || v.InputRevision != *b.InputRevision || v.Event <= event ||
			kind == "checks_finished" && !record.Equal(v.Dispatch, &failure) || kind == "guardrail_violation" && !record.Equal(v.Guardrail, &failure) {
			out.gap("verification", "decision_binding_mismatch", true, &ref)
			return nil
		}
		var owner ports.RunID
		if err := tx.QueryRowContext(ctx, "SELECT run_id FROM events WHERE task_id=? AND id=?", id, v.Event).Scan(&owner); err != nil || owner != b.Run {
			out.gap("verification", "decision_owner_unconfirmed", true, &ref)
			return nil
		}
		// Fold only the ledger prefix ending at this decision. Later
		// rechecks and repairs cannot consume a historical snapshot's budget.
		accumulated, byKey := verificationIssues(events[:i+1])
		for j, issue := range v.Issues {
			idx, ok := byKey[issue.VerificationIssueKey]
			if !ok || accumulated[idx].Event != v.Event {
				out.gap("verification", "unbound_issue", true, &ref)
				return nil
			}
			v.Issues[j].AutoReworks = accumulated[idx].AutoReworks
			v.Issues[j].EnvironmentRechecks = accumulated[idx].EnvironmentRechecks
		}
		f.Verification = &v
		f.RepairEligible = v.RepairAuthorized
		f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: *b, Event: v.Event, Source: ports.VerificationDispositionEvent, Instance: out.Source})
		break
	}
	if kind == "guardrail_violation" {
		return nil
	}
	return s.stallCheckFailures(ctx, tx, t, out, ref, receipt)
}

func (s *Local) stallCheckFailures(ctx context.Context, tx *sql.Tx, t taskRow, out *StallSnapshot, ref task.StallEvidenceRef, receipt stallFailureReceipt) error {
	f := &out.Facts
	b := &f.Binding
	id := t.Summary.Task.ID
	reject := func(reason string) {
		out.gap("checks", reason, true, &ref)
		f.Verification = nil
		f.Diagnostic = nil
		f.RepairEligible = false
		out.Checks = nil
		f.Refs = slices.DeleteFunc(f.Refs, func(r task.StallEvidenceRef) bool {
			return r.Source == ports.VerificationDispositionEvent && r.Run == b.Run
		})
	}
	if receipt.Failure != nil {
		if !batchIssueMatches(*receipt.Failure, f.Verification) {
			reject("batch_failure_mismatch")
		}
		return nil
	}
	checks, err := s.checkRows(ctx, tx, "SELECT "+checkFields+",0 FROM checks c WHERE c.task_id=? AND c.run_id=? AND c.attempt=? ORDER BY c.id", id, b.Run, b.Attempt)
	if err != nil {
		reject("check_receipts_unreadable")
		return nil
	}
	var criteria []ports.Criterion
	for _, c := range t.Spec.Contract.Acceptance {
		if c.Kind == ports.CommandCriterion {
			criteria = append(criteria, c)
		}
	}
	if len(criteria) != len(checks) {
		for _, criterion := range criteria {
			if !slices.ContainsFunc(checks, func(c ports.CheckReceipt) bool { return c.Criterion == criterion.ID }) {
				f.Missing = append(f.Missing, task.StallGap{Scope: "checks", Reason: "criterion_receipt_missing", Criterion: criterion.ID, Critical: true, Ref: &ref})
			}
		}
		reject("criterion_receipts_incomplete")
		return nil
	}
	var ids []int64
	var failed []string
	for i, check := range checks {
		if check.Criterion != criteria[i].ID {
			reject("criterion_receipt_mismatch")
			return nil
		}
		if check.Proof.RowID == nil || !record.Equal(check.Proof.Binding.ProductID, &b.Product) || !record.Equal(check.Proof.Binding.Base, &b.Base) {
			reject("check_receipt_unbound")
			return nil
		}
		ids = append(ids, *check.Proof.RowID)
		if check.State == "failed" {
			failed = append(failed, check.Criterion)
		}
	}
	// SaveChecks sorts failed criterion names, but both row IDs and
	// disposition issues follow the original contract order.
	slices.Sort(failed)
	if len(failed) == 0 || !slices.Equal(ids, receipt.Rows) || !slices.Equal(failed, receipt.Failed) {
		for _, check := range checks {
			if !slices.Contains(receipt.Rows, *check.Proof.RowID) || check.State == "failed" && !slices.Contains(receipt.Failed, check.Criterion) {
				f.Missing = append(f.Missing, task.StallGap{Scope: "checks", Reason: "criterion_receipt_missing", Criterion: check.Criterion, Critical: true, Ref: &ref})
			}
		}
		reject("failure_set_incomplete")
		return nil
	}
	if f.Verification != nil && len(f.Verification.Issues) != len(failed) {
		reject("issue_set_incomplete")
		return nil
	}
	index := 0
	for pos, check := range checks {
		if check.State != "failed" {
			continue
		}
		if check.Diagnostic == nil || check.Diagnostic.CommandIndex < 1 {
			reject("command_index_unconfirmed")
			return nil
		}
		if f.Verification != nil {
			issue := f.Verification.Issues[index]
			if !checkIssueMatches(issue, check) {
				reject("issue_receipt_mismatch")
				return nil
			}
			index++
		}
		diag := check.Diagnostic
		command, ok := checkCommandSummary(criteria[pos].Checks, diag.CommandIndex)
		if !ok {
			reject("command_index_unconfirmed")
			return nil
		}
		summary := task.StallCheck{Criterion: check.Criterion, Command: command, Ref: ref, Index: diag.CommandIndex, Exit: &diag.ExitCode}
		if f.Diagnostic == nil || ports.IsCheckEnvironmentCode(diag.Code) {
			f.Diagnostic = diag
		}
		out.Checks = append(out.Checks, summary)
	}
	return nil
}

// A batch invalidation has no per-command failure receipt. Its single
// synthetic issue must still be linked to the open dispatch above.
func batchIssueMatches(code ports.ErrorCode, v *ports.VerificationDisposition) bool {
	if code != ports.ErrProductChanged && code != ports.ErrGuardrailViolation {
		return false
	}
	if v == nil {
		return true
	}
	if len(v.Issues) != 1 {
		return false
	}
	issue := v.Issues[0]
	want, err := contract.CheckBatchVerificationIssue(code)
	return err == nil && issue.CheckRowID == nil && issue.ReceiptID == "" && issue.CommandIndex == 0 && issue.Attribution == want.Attribution && issue.VerificationIssueKey == want.VerificationIssueKey && issue.Code == want.Code
}

func checkIssueMatches(issue ports.VerificationIssue, c ports.CheckReceipt) bool {
	if !record.Equal(issue.CheckRowID, c.Proof.RowID) || issue.ReceiptID == "" || issue.ReceiptID != c.Proof.ReceiptID ||
		issue.Criterion != c.Criterion || issue.CommandIndex != c.Diagnostic.CommandIndex {
		return false
	}
	want, err := contract.CheckVerificationIssue(c)
	return err == nil && issue.VerificationIssueKey == want.VerificationIssueKey && issue.Attribution == want.Attribution &&
		issue.Code == want.Code && issue.ExitClass == want.ExitClass && issue.Responsible == want.Responsible && issue.Basis == want.Basis
}

func checkCommandSummary(commands [][]string, index int) (string, bool) {
	if index < 1 || index > len(commands) {
		return "", false
	}
	argv := commands[index-1]
	if len(argv) == 0 {
		return "", false
	}
	// Allowlist the executable only. Arguments and shell fragments stay private.
	switch argv[0] {
	case "go", "node", "npm", "pnpm", "yarn", "pytest", "python3", "cargo", "make", "sh", "bash":
		return argv[0] + " …", true
	default:
		return "command check", true
	}
}

// Only structured, dispatch-scoped events can support session advice.
// A generic failure, a model label or a transcript is insufficient.
func (out *StallSnapshot) executionFailure(ctx context.Context, tx *sql.Tx, id ports.TaskID) error {
	f := &out.Facts
	b := f.Binding
	if b.Dispatch < 1 || f.Retry.RepeatedKind != "execution_failure" || f.Stage != "implement" {
		return nil
	}
	var event ports.EventID
	var phase, category, state string
	err := tx.QueryRowContext(ctx, `SELECT id,coalesce(json_extract(detail_json,'$.phase'),''),
        coalesce(json_extract(detail_json,'$.category'),''),coalesce(json_extract(detail_json,'$.execution'),'')
        FROM events WHERE task_id=? AND run_id=? AND kind='worker_failure_evidence' AND id>?
        AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.dispatch_id')=?
        ORDER BY id DESC LIMIT 1`, id, b.Run, b.Dispatch, b.Attempt, b.Dispatch).Scan(&event, &phase, &category, &state)
	if err != nil {
		return err
	}
	ref := task.StallEvidenceRef{StallBinding: b, Event: event, Source: "worker_failure_evidence", Instance: out.Source}
	f.Refs = append(f.Refs, ref)
	if state == "" || state == "unknown" {
		f.Uncertainty = ports.ErrExecutionUnknown
		return nil
	}
	f.SessionFault = phase == "session" || category == "session" || category == "protocol"
	if !f.SessionFault {
		out.gap("execution", "session_cause_unconfirmed", false, &ref)
	}
	return nil
}
