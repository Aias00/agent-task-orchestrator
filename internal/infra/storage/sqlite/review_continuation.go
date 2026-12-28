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
	rows, err := tx.QueryContext(ctx, `SELECT e.run_id,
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
	for rows.Next() {
		var run ports.RunID
		var grant int
		var verdict string
		var product ports.ProductID
		var config ports.SHA256
		if err := rows.Scan(&run, &grant, &verdict, &product, &config); err != nil {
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
	return &c, nil
}
