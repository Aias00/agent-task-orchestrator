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

// Resolve a recheck from the selected run's own verification dispatch. The
// mutable publication is usable only when it names that exact verification.
func (out *StallSnapshot) recheckOrigin(ctx context.Context, tx *sql.Tx, t taskRow) ports.RunID {
	f := &out.Facts
	b := &f.Binding
	id := t.Summary.Task.ID
	reject := func(reason string) ports.RunID {
		out.gap("binding", reason, true, nil)
		b.Product = ""
		return ""
	}
	var producer ports.RunID
	var floor, limit ports.EventID
	if err := tx.QueryRowContext(ctx, "SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared'", id, b.Run).Scan(&limit); err != nil {
		return reject("recheck_preparation_missing")
	}
	if p := t.Product; p != nil && p.Run.RunID == b.Run && !f.Historical {
		b.Product, b.InputRevision, b.InputDigest = p.ID, p.InputRevision, shaValue(p.InputSHA256)
		producer, out.ProducerAttempt = p.ProducingRun, p.ProducingAttempt
		if p.Base != b.Base {
			return reject("recheck_base_mismatch")
		}
	}
	var event ports.EventID
	var product ports.ProductID
	var revision *ports.Revision
	var digest ports.SHA256
	var attempt ports.Attempt
	err := tx.QueryRowContext(ctx, `SELECT id,json_extract(detail_json,'$.product_id'),json_extract(detail_json,'$.input_revision'),
 json_extract(detail_json,'$.input_sha256'),json_extract(detail_json,'$.attempt') FROM events
 WHERE task_id=? AND run_id=? AND kind='verification_dispatch_open' AND json_extract(detail_json,'$.source')='checks'
 AND id>? ORDER BY id DESC LIMIT 1`, id, b.Run, limit).Scan(&event, &product, &revision, &digest, &attempt)
	if err == nil {
		if revision == nil || attempt < 1 || !contract.ValidSHA(digest) || b.Product != "" && b.Product != product || b.InputRevision != nil && !record.Equal(b.InputRevision, revision) || b.InputDigest != "" && b.InputDigest != digest {
			return reject("recheck_input_mismatch")
		}
		b.Product, b.InputDigest, b.Attempt, b.InputRevision = product, digest, attempt, revision
		f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: *b, Event: event, Source: "verification_dispatch_open", Instance: out.Source})
	} else if !errors.Is(err, sql.ErrNoRows) {
		return reject("recheck_dispatch_unreadable")
	}
	pin, err := readVerificationRecheck(ctx, tx, id, b.Run)
	if err != nil {
		return reject("recheck_pin_unreadable")
	}
	if pin != nil {
		var owner ports.RunID
		var kind, detail string
		if pin.Run != b.Run || pin.WorkerRun == "" || pin.WorkerAttempt < 1 || b.Product != "" && b.Product != pin.Product || producer != "" && (producer != pin.WorkerRun || out.ProducerAttempt != pin.WorkerAttempt) ||
			tx.QueryRowContext(ctx, "SELECT run_id,kind,detail_json FROM events WHERE task_id=? AND id=? AND id<?", id, pin.FailureEvent, limit).Scan(&owner, &kind, &detail) != nil {
			return reject("recheck_pin_mismatch")
		}
		switch kind {
		case ports.VerificationDispositionEvent:
			var v ports.VerificationDisposition
			if json.Unmarshal([]byte(detail), &v) != nil || v.Product != pin.Product || v.Run != owner || owner == pin.WorkerRun && v.Attempt != pin.WorkerAttempt || b.InputRevision != nil && *b.InputRevision != v.InputRevision {
				return reject("recheck_failure_mismatch")
			}
			b.InputRevision = &v.InputRevision
			if owner != pin.WorkerRun {
				prior, e := readVerificationRecheck(ctx, tx, id, owner)
				if e != nil || prior == nil || prior.WorkerRun != pin.WorkerRun || prior.WorkerAttempt != pin.WorkerAttempt || prior.Product != pin.Product {
					return reject("recheck_source_mismatch")
				}
			}
		case "worker_finished":
			var failure struct {
				Attempt  ports.Attempt `json:"attempt"`
				Status   string        `json:"status"`
				Reported bool          `json:"reported"`
				Dispatch ports.EventID `json:"dispatch_id"`
			}
			if json.Unmarshal([]byte(detail), &failure) != nil || failure.Attempt != pin.WorkerAttempt || owner != pin.WorkerRun || failure.Status != "blocked" || !failure.Reported || failure.Dispatch < 1 {
				return reject("worker_recovery_mismatch")
			}
			out.ProducerDispatch = failure.Dispatch
		default:
			return reject("recheck_failure_unreadable")
		}
		b.Product, producer, out.ProducerAttempt = pin.Product, pin.WorkerRun, pin.WorkerAttempt
		f.Refs = append(f.Refs, task.StallEvidenceRef{StallBinding: task.StallBinding{Task: b.Task, Child: b.Child, Generation: b.Generation, Run: owner, Product: b.Product}, Event: pin.FailureEvent, Source: kind, Instance: out.Source})
	}
	if !contract.ValidProduct(b.Product) || !contract.ValidSHA(b.InputDigest) && pin == nil {
		return reject("recheck_product_missing")
	}
	// Look only before the selected preparation. Never borrow a newer
	// publication, even when its product happens to have the same tree.
	var origin ports.RunID
	var turn ports.Attempt
	err = tx.QueryRowContext(ctx, `SELECT id,run_id,json_extract(detail_json,'$.attempt') FROM events
 WHERE task_id=? AND kind=? AND id<? AND json_extract(detail_json,'$.snapshot.product_id')=?
 AND (?='' OR run_id=?) AND (?=0 OR json_extract(detail_json,'$.attempt')=?) ORDER BY id DESC LIMIT 1`,
		id, ports.AttemptAfterEvent, limit, b.Product, producer, producer, out.ProducerAttempt, out.ProducerAttempt).Scan(&floor, &origin, &turn)
	if err != nil || turn < 1 {
		return reject("producer_boundary_missing")
	}
	if b.Attempt == 0 {
		// Reviews can run on a verification-only path without a checks receipt.
		var verified ports.Attempt
		if tx.QueryRowContext(ctx, "SELECT json_extract(detail_json,'$.attempt') FROM events WHERE task_id=? AND run_id=? AND kind='review_result_recorded' AND json_extract(detail_json,'$.product_id')=? ORDER BY id DESC LIMIT 1", id, b.Run, b.Product).Scan(&verified) == nil {
			b.Attempt = verified
		}
	}
	out.ProducerAttempt = turn
	// Intermediate verification runs are admissible only with a matching
	// verification receipt and no intervening worker dispatch.
	if producer == "" && pin == nil && b.InputRevision == nil {
		return reject("producer_input_missing")
	}
	var crossed bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND kind='worker_dispatch_open' AND id>? AND id<?)`, id, floor, limit).Scan(&crossed) != nil || crossed {
		return reject("producer_chain_interrupted")
	}
	return origin
}

// Checks bind the revision. Reviewer calls only repeat the product and
// digest. A supplied revision must still agree, regardless of the source.
func matchingRecheckDispatches(ctx context.Context, tx *sql.Tx, id ports.TaskID, run ports.RunID, b task.StallBinding) bool {
	var divergent bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='verification_dispatch_open' AND (
 json_extract(detail_json,'$.product_id') IS NOT ? OR json_extract(detail_json,'$.input_sha256') IS NOT ? OR
 ((json_extract(detail_json,'$.source') IS NOT 'reviewer' OR json_type(detail_json,'$.input_revision') IS NOT NULL)
 AND json_extract(detail_json,'$.input_revision') IS NOT ?)))`, id, run, b.Product, b.InputDigest, *b.InputRevision).Scan(&divergent)
	return err == nil && !divergent
}

func (out *StallSnapshot) recheckLinks(ctx context.Context, tx *sql.Tx, id ports.TaskID, producer task.StallEvidenceRef) error {
	f := &out.Facts
	b := &f.Binding
	if producer.InputRevision == nil || !contract.ValidSHA(producer.InputDigest) || b.InputRevision != nil && !record.Equal(b.InputRevision, producer.InputRevision) || b.InputDigest != "" && b.InputDigest != producer.InputDigest {
		return record.Error(ports.ErrBindingChanged)
	}
	b.InputRevision, b.InputDigest = producer.InputRevision, producer.InputDigest
	if !matchingRecheckDispatches(ctx, tx, id, b.Run, *b) {
		return record.Error(ports.ErrBindingChanged)
	}
	rows, err := readRows(ctx, tx, func(s scanner) (r ports.RunID, e error) {
		e = s.Scan(&r)
		return
	}, `SELECT e.run_id FROM events e JOIN runs r ON r.id=e.run_id AND r.task_id=e.task_id
 WHERE e.task_id=? AND e.id>? AND e.id < (SELECT id FROM events WHERE task_id=e.task_id AND run_id=? AND kind='run_prepared')
 AND r.phase='settled' AND r.kind='recheck' AND e.kind='verification_dispatch_open' AND json_extract(e.detail_json,'$.source')='checks'
 AND json_extract(e.detail_json,'$.product_id')=? AND json_extract(e.detail_json,'$.input_sha256')=?
 AND json_extract(e.detail_json,'$.input_revision')=?
 GROUP BY e.run_id ORDER BY max(e.id) DESC LIMIT 101`, id, producer.Dispatch, b.Run, b.Product, b.InputDigest, *b.InputRevision)
	if err != nil {
		return err
	}
	if len(rows) > 100 {
		out.gap("history", "recheck_window_truncated", true, nil)
		rows = rows[:100]
	}
	slices.Reverse(rows)
	for _, run := range rows {
		var raw string
		err := tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared'", id, run).Scan(&raw)
		var mode ports.RunPreparationMode
		if err != nil || !matchingRecheckDispatches(ctx, tx, id, run, *b) || json.Unmarshal([]byte(raw), &mode) != nil || !record.Equal(mode.Generation, b.Generation) {
			out.gap("history", "recheck_link_mismatch", true, nil)
			continue
		}
		out.Rechecks = append(out.Rechecks, run)
	}
	return nil
}

// A panel is a participation ledger even when it has no aggregate result.
// Cross review reuses member identity, so count each member once per group.
func (out *StallSnapshot) panelParticipants(ctx context.Context, tx *sql.Tx, id ports.TaskID, runs string, prior ports.RunID) error {
	f := &out.Facts
	type entry struct {
		ref                       task.StallEvidenceRef
		member, state, groupState string
		count                     int
	}
	rows, err := readRows(ctx, tx, func(s scanner) (m entry, e error) {
		ref := &m.ref
		ref.StallBinding = f.Binding
		ref.Dispatch, ref.Attempt = 0, 0
		ref.Source, ref.Instance = "review_group", out.Source
		e = s.Scan(&ref.Group, &ref.Run, &ref.Product, &ref.Round, &m.groupState, &m.count, &m.member, &m.state, &ref.Event)
		return
	}, `SELECT g.id,g.run_id,g.product_id,g.round,g.state,
 (SELECT count(*) FROM review_members x WHERE x.group_id=g.id AND x.state<>'completed' )+
 (SELECT count(*) FROM events t WHERE t.run_id=g.run_id AND t.task_id=g.task_id AND t.kind='review_turn_recorded'
 AND json_extract(t.detail_json,'$.group_id')=g.id AND NOT EXISTS(SELECT 1 FROM review_members m WHERE m.group_id=g.id AND m.member_id=json_extract(t.detail_json,'$.member_id')))+
 (SELECT count(*) FROM review_responses z WHERE z.group_id=g.id AND z.state<>'completed')+
 (SELECT count(*) FROM review_members r WHERE g.cross_review=1 AND r.group_id=g.id AND NOT EXISTS(
 SELECT 1 FROM review_responses z WHERE z.group_id=g.id AND z.member_id=r.member_id)),
 coalesce(m.member_id,''),coalesce(m.state,''),coalesce((SELECT min(e.id) FROM events e WHERE e.task_id=g.task_id AND e.run_id=g.run_id
 AND e.kind IN ('review_turn_started','review_turn_recorded','review_turn_failed')
 AND json_extract(e.detail_json,'$.group_id')=g.id AND json_extract(e.detail_json,'$.member_id')=m.member_id
 AND json_extract(e.detail_json,'$.round')=g.round),0)
 FROM review_groups g LEFT JOIN review_members m ON m.group_id=g.id
 WHERE g.task_id=? AND g.run_id IN (SELECT value FROM json_each(?)) ORDER BY g.id DESC,m.position LIMIT 1001`, id, runs)
	if err != nil {
		return err
	}
	if len(rows) > 1000 {
		out.gap("history", "panel_window_truncated", true, nil)
		rows = rows[:1000]
	}
	seen := map[int64]bool{}
	for _, m := range rows {
		ref := m.ref
		producer, ok := out.reviewProducer(ref, prior)
		if !ok {
			if ref.Run == f.Binding.Run {
				out.gap("review", "panel_product_unconfirmed", false, &ref)
			}
			continue
		}
		ref.InputRevision, ref.InputDigest = producer.InputRevision, producer.InputDigest
		ref.Attempt = producer.Attempt
		if ref.Run == producer.Run {
			ref.Dispatch = producer.Dispatch
		}
		idx := slices.IndexFunc(f.Reviews, func(v task.StallReview) bool {
			return v.Ref.Group == ref.Group && v.Ref.Run == ref.Run && v.Ref.Product == ref.Product && v.Ref.Round == ref.Round
		})
		if idx >= 0 {
			ref = f.Reviews[idx].Ref
		}
		if m.ref.Event > 0 && m.ref.Event <= producer.Dispatch {
			out.gap("review", "turn_before_producer", false, &ref)
			continue
		}
		if !seen[ref.Group] {
			seen[ref.Group] = true
			if idx < 0 || m.groupState != "completed" || m.count != 0 || m.member == "" {
				out.gap("review", "panel_incomplete", false, &ref)
				if idx >= 0 {
					f.Reviews[idx].Complete = false
				}
			}
		}
		if m.member == "" || m.state == "pending" || m.state == "not_run" {
			continue
		}
		if m.state != "completed" && m.ref.Event == 0 {
			out.gap("review", "turn_unconfirmed", false, &ref)
			continue
		}
		if m.ref.Event > 0 {
			ref.Event = m.ref.Event
			ref.Source = "review_turn"
		}
		f.Reviewers = append(f.Reviewers, task.StallParticipant{ID: m.member, Ref: ref})
	}
	return nil
}

func (out *StallSnapshot) reviewProducer(ref task.StallEvidenceRef, prior ports.RunID) (task.StallEvidenceRef, bool) {
	f := &out.Facts
	for _, round := range f.Rounds {
		r := round.Ref
		if r.Product == "" || r.Product != ref.Product {
			continue
		}
		if ref.Run == r.Run && (ref.Attempt == 0 || ref.Attempt == r.Attempt) || f.VerificationOnly && r.Run == prior && (ref.Run == f.Binding.Run || slices.Contains(out.Rechecks, ref.Run)) {
			return r, true
		}
	}
	return task.StallEvidenceRef{}, false
}
