package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) LifecycleEvents(ctx context.Context, id ports.TaskID, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, err error) {
	if cursor < 0 || limit < 1 || limit > 100 {
		return out, record.Error(ports.ErrUsage)
	}
	out.Entries = []ports.LifecycleEntry{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT id,run_id,kind,substr(detail_json,1,16384),created_at FROM events WHERE task_id=? AND id>? AND kind<>'execution_board_phase'`
		args := []any{id, cursor}
		if run != nil {
			query += " AND run_id=?"
			args = append(args, *run)
		}
		args = append(args, limit+1)
		rows, e := tx.QueryContext(ctx, query+" ORDER BY id LIMIT ?", args...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var entry ports.LifecycleEntry
			var kind, raw string
			var at float64
			if e := rows.Scan(&entry.Cursor, &entry.RunID, &kind, &raw, &at); e != nil {
				return e
			}
			if len(out.Entries) == limit {
				next := out.Entries[limit-1].Cursor
				out.Next = &next
				break
			}
			entry.EventID = fmt.Sprintf("sqlite:%s:%d", id, entry.Cursor)
			entry.TaskID, entry.At = id, record.Time(at)
			entry.Kind, entry.Facts = record.LifecycleFacts(kind, raw)
			if command, ok := entry.Facts["command_id"].(string); ok {
				entry.CommandID = ports.CommandID(command)
				delete(entry.Facts, "command_id")
			}
			out.Entries = append(out.Entries, entry)
		}
		return rows.Err()
	})
	return
}

func runLifecycleFacts(ctx context.Context, p ports.RunPreparation) map[string]any {
	facts := map[string]any{"checks_only": p.ChecksOnly, "verification_only": p.VerificationOnly,
		"run_kind": p.Kind, "provider": p.Frozen.Contract.Agent.Kind, "worker_transport": p.Frozen.Contract.Agent.Transport}
	if p.ForceHostCheckResume {
		facts["force_host_check_resume"] = true
	}
	if p.Task.Generation != nil {
		facts["generation"] = *p.Task.Generation
	}
	if a := ports.Ingress(ctx); a != nil {
		facts["ingress_id"] = a.ID
		if a.LogicalID != "" {
			facts["operation_id"] = a.LogicalID
		}
	}
	if command := ports.LifecycleCommand(ctx); command != "" {
		facts["command_id"] = command
	}
	return facts
}

// IngressRun is a read-only reconciliation against the owner event committed
// with run preparation. It cannot grant run ownership or repair dispatch.
func (s *Local) IngressRun(ctx context.Context, id string, task ports.TaskID) (found ports.TaskID, run ports.RunID, operation string, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, `SELECT task_id,run_id,COALESCE(json_extract(detail_json,'$.operation_id'),'') FROM events
			WHERE kind='run_prepared' AND (?='' OR task_id=?) AND
			CASE WHEN json_valid(detail_json) THEN json_extract(detail_json,'$.ingress_id') END=?
			LIMIT 2`, task, task, id)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if found != "" {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if e := rows.Scan(&found, &run, &operation); e != nil {
				return e
			}
		}
		return rows.Err()
	})
	return
}
