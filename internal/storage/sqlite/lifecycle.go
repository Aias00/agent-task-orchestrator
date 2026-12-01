package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func (s *Local) LifecycleEvents(ctx context.Context, id ports.TaskID, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, err error) {
	if cursor < 0 || limit < 1 || limit > 100 {
		return out, record.Error(ports.ErrUsage)
	}
	out.Entries = []ports.LifecycleEntry{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		query := `SELECT id,run_id,kind,substr(detail_json,1,16384),created_at FROM events WHERE task_id=? AND id>?`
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
			entry.Kind, entry.Facts = lifecycleFacts(kind, raw)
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

func lifecycleFacts(kind, raw string) (string, map[string]any) {
	switch kind {
	case "task_created", "run_prepared", "run_request_prepared", "run_launch_reserved", "run_launch_settled", "run_launch_reconciled",
		"runtime_run_owner", "worker_dispatch_open", "worker_dispatch_resolved", "worker_started", "worker_finished", "worker_usage",
		"worker_process_observed", "native_turn_started", "native_turn_terminal", "native_input_rejected", "worker_handoff", "worker_context_rejected", "worker_failure_evidence", "worker_cleanup_blocked", "runtime_incident", "runtime_reconciliation",
		"verification_dispatch_open", "verification_dispatch_resolved", "checks_finished", "recheck_completed",
		"review_turn_started", "review_turn_recorded", "review_turn_failed", "review_group_interrupted",
		"acpx_ack_intent", "acpx_ack", "acpx_capability_witness", "question_opened", "question_answered", "acceptance_recorded",
		"task_input_stored", "task_input_snapshot", "task_input_offer", "native_input_grant", "native_input_offered", "native_input_ack",
		"native_input_reconciled", "task_input_continuation_required", "host_git_finalization", "stop_requested", "stop_observed",
		"run_settled", "dependency_manifest", "notification_enqueued", "notification_disposed", "notification_dispatch_intent", "notification_sent":
	default:
		return "unclassified_event", nil
	}
	doc, _ := record.Decode[record.Object](raw)
	facts := make(map[string]any)
	for _, key := range []string{"revision", "attempt", "generation", "dispatch_id", "covered_revision", "reconciled_event_id"} {
		if n, err := strconv.ParseInt(string(doc[key]), 10, 64); err == nil && n >= 0 {
			facts[key] = n
		}
	}
	for _, key := range []string{"checks_only", "verification_only", "passed", "checks_passed", "worker_timed_out", "reported", "queue_receipt"} {
		if v := string(doc[key]); v == "true" || v == "false" {
			facts[key] = v == "true"
		}
	}
	for _, key := range []string{"state", "outcome", "source", "provider", "run_kind", "worker_transport", "status", "State"} {
		switch v := record.Get[string](doc, key); v {
		case "applied", "unknown", "prepared", "not_issued", "rejected", "pending", "started", "recorded",
			"completed", "blocked", "waiting_input", "stopped", "failed", "passed", "operator_reconciled",
			"launching", "running", "settled", "checks", "review", "worker", "sent", "muted", "cancelled", "unsupported", "needs_input", "initial", "resume", "recheck", "host_git",
			"codex", "codex_cli", "codex_mcp", "codex_app", "codex_acpx", "dsh", "agy", "cursor", "claude", "pi", "batch", "app_server":
			if key == "State" {
				key = "state"
			}
			facts[key] = v
		}
	}
	for key, prefix := range map[string]string{"ingress_id": "ingress", "command_id": "command", "notice_id": "notice", "request_id": "request"} {
		if v := record.Get[string](doc, key); contract.ValidID(v, prefix) {
			facts[key] = v
		}
	}
	return kind, facts
}

func runLifecycleFacts(ctx context.Context, p ports.RunPreparation) map[string]any {
	facts := map[string]any{"checks_only": p.ChecksOnly, "verification_only": p.VerificationOnly,
		"run_kind": p.Kind, "provider": p.Frozen.Contract.Agent.Kind, "worker_transport": p.Frozen.Contract.Agent.Transport}
	if p.Task.Generation != nil {
		facts["generation"] = *p.Task.Generation
	}
	if a := ports.Ingress(ctx); a != nil {
		facts["ingress_id"] = a.ID
	}
	if command := ports.LifecycleCommand(ctx); command != "" {
		facts["command_id"] = command
	}
	return facts
}

// IngressRun is a read-only reconciliation against the owner event committed
// with run preparation. It cannot grant run ownership or repair dispatch.
func (s *Local) IngressRun(ctx context.Context, id string, task ports.TaskID) (found ports.TaskID, run ports.RunID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, `SELECT task_id,run_id FROM events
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
			if e := rows.Scan(&found, &run); e != nil {
				return e
			}
		}
		return rows.Err()
	})
	return
}
