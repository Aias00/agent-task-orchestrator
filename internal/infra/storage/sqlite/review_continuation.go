package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Rebuild the unresolved review series inside the same transaction that prepares
// the resume. A stop may have discarded the stage or interrupted settlement after
// a verdict was saved. Only the final single/panel receipt consumes a round.
// Include preparations without a verdict so interrupted grants survive exactly once.
func reviewContinuation(ctx context.Context, tx *sql.Tx, p ports.RunPreparation, cfg *ports.ReviewerConfig) (*ports.ReviewContinuation, error) {
	if p.Kind != ports.RunResume || p.VerificationOnly || cfg == nil {
		return nil, nil
	}
	// A human-approved standalone repair binds a new work order to an
	// existing run and product (validated at AppendInput). Ordinary input
	// and graph materials cannot begin a new review series.
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.run_id, COALESCE(r.id,0),
		COALESCE(json_extract(e.detail_json,'$.review_budget'),0),
		COALESCE(r.verdict,''), COALESCE(r.product_id,''), COALESCE(r.reviewer_sha256,'')
		FROM events e LEFT JOIN reviews r ON r.task_id=e.task_id AND r.run_id=e.run_id
		WHERE e.task_id=?1 AND e.kind='run_prepared'
		AND e.id > COALESCE((SELECT MAX(i.id) FROM events i
			WHERE i.task_id=?1 AND i.kind='task_input_stored'
			AND json_extract(i.detail_json,'$.repair_source.task_id')=?1
			AND json_extract(i.detail_json,'$.repair_source.run_id')<>''
			AND json_extract(i.detail_json,'$.repair_source.product_id')<>''
			AND json_extract(i.detail_json,'$.repair_source.generation') IS NULL),0)
		AND json_extract(e.detail_json,'$.generation') IS ?2
		AND json_extract(e.detail_json,'$.run_kind') IN ('initial','resume')
		AND COALESCE(json_extract(e.detail_json,'$.verification_only'),0)=0
		ORDER BY e.id,r.id`, p.Task.ID, p.Task.Generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var c ports.ReviewContinuation
	var previous ports.RunID
	var firstPrep, prep ports.EventID
	for rows.Next() {
		var run ports.RunID
		var reviewID int64
		var grant int
		var verdict string
		var product ports.ProductID
		var config ports.SHA256
		if err := rows.Scan(&prep, &run, &reviewID, &grant, &verdict, &product, &config); err != nil {
			return nil, err
		}
		if run != previous && grant > 0 && c.Used > 0 {
			c.GrantedLimit = c.Used + grant
		}
		previous = run
		// Never reconnect a stale series across a reviewer replacement.
		switch {
		case verdict == "approve" || (verdict != "" && config != cfg.Digest):
			c = ports.ReviewContinuation{}
		case verdict == "request_changes":
			if c.Used == 0 {
				c.FirstReviewID = reviewID
				firstPrep = prep
			}
			c.Used++
			c.RunID, c.ProductID = run, product
		}
	}
	if err := rows.Err(); err != nil || c.Used == 0 {
		return nil, err
	}
	if c.RunID == "" || c.ProductID == "" {
		return nil, record.Error(ports.ErrInvalidEvidence)
	}
	if err := restoreRepairFailures(ctx, tx, p.Task, firstPrep, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// A budget question prepared by an older binary predates the first-receipt
// reference. Match its original binding and use the ledger's reconstructed ID.
func sameReviewSeries(prior, current ports.ReviewContinuation) bool {
	if prior.FirstReviewID == 0 {
		prior.FirstReviewID = current.FirstReviewID
	}
	return prior == current
}

// Recover actual dispatch outcomes, never the counters copied into run_prepared.
// STOP may erase the stage. A launch without a receipt consumes nothing.
// The first rejection's preparation fences off accepted or replaced series.
func restoreRepairFailures(ctx context.Context, tx *sql.Tx, task ports.TaskBinding, firstPrep ports.EventID, c *ports.ReviewContinuation) error {
	rows, err := tx.QueryContext(ctx, `SELECT d.id,json_extract(e.detail_json,'$.complete'),
		COALESCE(json_extract(e.detail_json,'$.failure_signature'),''),
		COALESCE(json_extract(e.detail_json,'$.execution_failures'),0)
		FROM events e
		JOIN events d ON d.id=json_extract(e.detail_json,'$.dispatch_id')
		 AND d.task_id=e.task_id AND d.run_id=e.run_id AND d.kind='worker_dispatch_open'
		 AND d.id<e.id AND json_extract(d.detail_json,'$.attempt')=json_extract(e.detail_json,'$.attempt')
		JOIN events p ON p.task_id=e.task_id AND p.run_id=e.run_id AND p.kind='run_prepared'
		 AND p.id>=?2 AND p.id<d.id
		WHERE e.task_id=?1 AND e.id>?2 AND e.kind IN ('worker_repair_coverage','worker_repair_failure')
		 AND json_extract(p.detail_json,'$.generation') IS ?3
		 AND json_extract(p.detail_json,'$.run_kind') IN ('initial','resume')
		 AND COALESCE(json_extract(p.detail_json,'$.verification_only'),0)=0
		ORDER BY d.id,e.id`, task.ID, firstPrep, task.Generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	var last ports.EventID
	for rows.Next() {
		var dispatch ports.EventID
		var complete bool
		var signature string
		var used int
		if err := rows.Scan(&dispatch, &complete, &signature, &used); err != nil {
			return err
		}
		if dispatch == last {
			continue
		}
		last = dispatch
		if complete {
			c.RepairSignature, c.RepairStreak = "", 0
			continue
		}
		c.RepairFailures = max(c.RepairFailures+1, used)
		if signature != "" && signature == c.RepairSignature {
			c.RepairStreak++
		} else {
			c.RepairSignature, c.RepairStreak = signature, 0
		}
	}
	return rows.Err()
}
