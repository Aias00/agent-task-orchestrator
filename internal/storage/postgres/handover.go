package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/jackc/pgx/v5"
)

// CheckPythonRollback checks the PG portion of an offline binary handover to
// Python v2.4.0. It preserves all data and leaves cluster admission drained.
func (s *Store) CheckPythonRollback(ctx context.Context, targetSchema int, confirmed bool) (out ports.HealthView, err error) {
	if !confirmed || s.PolicySHA == "" {
		return out, record.Error(ports.ErrUsage)
	}
	const pythonV240Schema = 5
	if targetSchema != pythonV240Schema || ports.PGSchemaVersion != pythonV240Schema {
		return out, record.Error(ports.ErrUnsupportedVersion)
	}
	err = s.tx(ctx, false, false, func(tx pgx.Tx) error {
		for _, key := range []int64{817263019, 817263020} {
			if _, e := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); e != nil {
				return e
			}
		}
		if _, e := s.checkMeta(ctx, tx, s.PolicySHA, false); e != nil {
			return e
		}
		var draining, dshRegistered bool
		if e := tx.QueryRow(ctx, `SELECT draining,
			EXISTS(SELECT 1 FROM jsonb_each(COALESCE(NULLIF(policy->'principals', 'null'::jsonb), '{}'::jsonb)) AS p
				WHERE p.value ? 'dsh_session_id')
			FROM ato_cluster.meta WHERE singleton FOR UPDATE`).Scan(&draining, &dshRegistered); e != nil {
			return e
		}
		if !draining {
			return &ports.APIError{Code: ports.ErrRuntimeDraining, Message: "Enable persistent cluster drain before checking binary rollback."}
		}
		if e := quiescent(ctx, tx, true); e != nil {
			return e
		}
		if dshRegistered {
			return &ports.APIError{Code: ports.ErrRuntimeHandoverIncompatible, Message: "Python v2.4.0 cannot load the pinned DSH principal registration."}
		}
		var unsettled, parentHistory bool
		if e := tx.QueryRow(ctx, `SELECT
			EXISTS(SELECT 1 FROM ato_cluster.tasks WHERE input_publish_run IS NOT NULL
				OR status IN ('queued','dispatch_unknown','reconciling','stop_requested','waiting_input','awaiting_acceptance')
				OR snapshot->'execution'->>'state' IN ('active','running','unknown')),
			EXISTS(SELECT 1 FROM ato_cluster.workflows)`).Scan(&unsettled, &parentHistory); e != nil {
			return e
		}
		if unsettled {
			return record.Error(ports.ErrBusy)
		}
		// Both implementations use the same PG table and task ID namespace.
		// A schema number cannot establish parent checkpoint/bundle compatibility.
		if parentHistory {
			return &ports.APIError{Code: ports.ErrRuntimeHandoverIncompatible, Message: "Parent task history requires a compatible workflow checkpoint and bundle reader."}
		}
		return nil
	})
	if err == nil {
		out = s.health()
		out.Status = "pg_preflight_passed"
	}
	return
}
