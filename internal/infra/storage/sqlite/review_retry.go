package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Only a settled, exhausted reviewer format error may reuse implementation.
// A worker protocol failure, a rejected verdict or a different generation must
// never select this path. Re-run independent checks under the new run binding.
func reviewRetry(ctx context.Context, tx *sql.Tx, t taskRow, p ports.RunPreparation) (*ports.ReviewRetry, error) {
	if p.Kind != ports.RunResume || p.VerificationOnly || t.active == nil || t.Product == nil || t.Reviewer == nil ||
		t.Summary.State != "blocked" || t.Summary.Blocker == nil || *t.Summary.Blocker != "INVALID_PROTOCOL" ||
		t.Product.Run.RunID != *t.active || t.HostGit != nil {
		return nil, nil
	}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT f.detail_json FROM events f JOIN events a
 ON a.task_id=f.task_id AND a.run_id=f.run_id AND a.kind='run_prepared'
 WHERE f.task_id=? AND f.run_id=? AND f.kind='review_failed'
 AND json_extract(f.detail_json,'$.format_attempts')=3
 AND json_extract(f.detail_json,'$.code')='INVALID_PROTOCOL'
 AND json_extract(a.detail_json,'$.generation') IS ?
 AND json_extract(a.detail_json,'$.run_kind') IN ('initial','resume')
 AND COALESCE(json_extract(a.detail_json,'$.verification_only'),0)=0
 ORDER BY f.id DESC LIMIT 1`, p.Task.ID, *t.active, p.Task.Generation).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	failure, err := record.Decode[struct {
		Retry *ports.ReviewRetry `json:"retry"`
	}](raw)
	if err != nil {
		return nil, err
	}
	r := failure.Retry
	if r == nil || r.Source != *t.active || r.Product != t.Product.ID || r.Reviewer != t.Reviewer.Digest || r.Spec != t.Spec.Digest {
		return nil, nil
	}
	return r, nil
}
