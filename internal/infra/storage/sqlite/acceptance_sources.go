package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// AcceptanceSuggestions returns only structured suggestions from settled worker
// dispatches. The join binds both receipts to the task and exact run.
func (s *Local) AcceptanceSuggestions(ctx context.Context, task ports.TaskID, run ports.RunID) (out map[string]ports.AcceptanceSource, err error) {
	out = make(map[string]ports.AcceptanceSource)
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT e.id,e.detail_json FROM events e
			WHERE e.task_id=? AND e.run_id=? AND e.kind='worker_finished'
				AND json_type(e.detail_json,'$.acceptance_suggestions')='array'
				AND json_extract(e.detail_json,'$.reported')=1
				AND EXISTS(SELECT 1 FROM events resolved
					WHERE resolved.task_id=e.task_id AND resolved.run_id=e.run_id AND resolved.id<e.id
						AND resolved.kind='worker_dispatch_resolved' AND json_extract(resolved.detail_json,'$.state')='applied'
						AND json_extract(resolved.detail_json,'$.dispatch_id')=json_extract(e.detail_json,'$.dispatch_id'))
			ORDER BY e.id`, task, run)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id ports.EventID
			var raw string
			if err := rows.Scan(&id, &raw); err != nil {
				return err
			}
			doc, err := record.Decode[record.Object](raw)
			if err != nil {
				return err
			}
			for _, criterion := range record.Get[[]string](doc, "acceptance_suggestions") {
				out[criterion] = ports.AcceptanceSource{Kind: "worker_suggestion", State: "suggested",
					Task: task, Run: run, Event: id, Instance: s.instance}
			}
		}
		return rows.Err()
	})
	return
}
