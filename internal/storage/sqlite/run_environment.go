package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

var _ ports.RunProcessEvidenceTx = (*Local)(nil)

func (s *Local) RecordRunChild(ctx context.Context, b ports.RunBinding, id ports.ProcessIdentity, launch *ports.WorkerLaunchEnvironment) error {
	return s.recordChild(ctx, b, &id, func(tx *sql.Tx, r ports.RunRecord) error {
		if r.Child != nil {
			return record.Error(ports.ErrBusy)
		}
		_, err := s.event(ctx, tx, b.Task.ID, &b.RunID, ports.RunChildStartedEvent, ports.RunProcessEvent{
			Version: 1, Scope: contract.RunEnvironmentScope(b.Task, b.RunID), Attempt: b.Attempt,
			Fingerprint: contract.RunProcessFingerprint(b.RunID, id), Launch: launch,
		})
		return err
	})
}

func (s *Local) RecordRunChildCleanup(ctx context.Context, b ports.RunBinding, child ports.ProcessIdentity, disposition ports.ProcessDisposition) error {
	return s.recordChild(ctx, b, nil, func(tx *sql.Tx, r ports.RunRecord) error {
		if r.Child == nil || *r.Child != child {
			return record.Error(ports.ErrBindingChanged)
		}
		return s.runProcessObservation(ctx, tx, r, child, ports.RunChildCleanupEvent, disposition, "executor_cleanup")
	})
}

func (s *Local) SettleStopWithChild(ctx context.Context, req ports.StopRequest, disposition ports.ProcessDisposition, child *ports.ProcessIdentity, observed ports.ProcessDisposition) error {
	return s.settleStop(ctx, req, disposition, func(tx *sql.Tx, r ports.RunRecord) error {
		// The executor can record cleanup itself while STOP is inspecting.
		// Only the still-retained child can receive the STOP observation.
		if child == nil || r.Child == nil || *r.Child != *child {
			return nil
		}
		return s.runProcessObservation(ctx, tx, r, *child, ports.RunChildCleanupEvent, observed, "stop_cleanup")
	})
}

func (s *Local) runProcessObservation(ctx context.Context, tx *sql.Tx, r ports.RunRecord, child ports.ProcessIdentity, kind string, disposition ports.ProcessDisposition, source string) error {
	task, run := r.Binding.Task.ID, r.Binding.RunID
	var start ports.EventID
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events WHERE task_id=? AND run_id=?
		AND kind=? ORDER BY id DESC LIMIT 1`, task, run, ports.RunChildStartedEvent).Scan(&start, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Retained legacy identity has no environment start receipt.
	}
	if err != nil {
		return err
	}
	var prior ports.RunProcessEvent
	if json.Unmarshal([]byte(raw), &prior) != nil || prior.Version != 1 ||
		prior.Fingerprint != contract.RunProcessFingerprint(run, child) {
		return nil
	}
	_, err = s.event(ctx, tx, task, &run, kind, ports.RunProcessEvent{
		Version: 1, Scope: prior.Scope, Start: start, Disposition: disposition, Source: source,
	})
	return err
}
