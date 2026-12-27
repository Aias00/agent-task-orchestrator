package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// FeishuFinalSummary reads only the summary bound to the currently accepted
// product. The host first authorizes the task and its original result key.
func (s *Local) FeishuFinalSummary(ctx context.Context, task ports.TaskID, product ports.Product) (string, error) {
	var summary string
	err := s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.summary') FROM events
		WHERE task_id=? AND run_id=? AND kind='feishu_final_result' AND json_extract(detail_json,'$.product_id')=?
		ORDER BY id DESC LIMIT 1`, task, product.Run.RunID, product.ID).Scan(&summary)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return summary, err
}
