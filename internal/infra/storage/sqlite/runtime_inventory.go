package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// RuntimeRun reads the active run and its version declaration from one
// snapshot. The caller separately observes liveness for that exact identity.
func (s *Local) RuntimeRun(ctx context.Context, id ports.TaskID) (run *ports.RunRecord, owner *ports.RuntimeInstance, err error) {
	run, owner, _, err = s.runtimeTask(ctx, id, false)
	return
}

// RuntimeTask reads the run and any handover blocker from the same task snapshot.
func (s *Local) RuntimeTask(ctx context.Context, id ports.TaskID) (*ports.RunRecord, *ports.RuntimeInstance, *ports.Incident, error) {
	return s.runtimeTask(ctx, id, true)
}

func (s *Local) runtimeTask(ctx context.Context, id ports.TaskID, inventory bool) (run *ports.RunRecord, owner *ports.RuntimeInstance, incident *ports.Incident, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		task, e := s.task(ctx, tx, id)
		if e != nil {
			return e
		}
		if inventory {
			// An archived worktree is stable for handover, but still prevents
			// PrepareRun until restored. Keep checking its effect ledger.
			handover := task
			if handover.WorktreeState == "archived" {
				handover.WorktreeState = ""
			}
			var api *ports.APIError
			switch e := s.idle(ctx, tx, handover); {
			case e == nil, record.Is(e, ports.ErrBusy):
			case errors.As(e, &api) && (api.Code == ports.ErrCleanupBlocked || api.Code == ports.ErrExecutionUnknown ||
				api.Code == ports.ErrInputDeliveryUnknown || api.Code == ports.ErrACPXDeliveryUnknown):
				incident = &ports.Incident{
					Ref:   ports.EventRef{SourceInstance: s.instance, TaskID: id, RunID: task.active},
					State: ports.EffectUnknown, Reason: api.Code,
				}
			default:
				return e
			}
		}
		if task.active == nil {
			return nil
		}
		current, e := s.run(ctx, tx, task, *task.active)
		if e != nil || current.State == ports.RunSettled && current.Child == nil {
			return e
		}
		run = &current
		if incident != nil {
			incident.Run = current.Binding
		}
		if current.Executor == nil {
			return nil
		}
		var raw string
		e = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=?
			AND kind='runtime_run_owner' ORDER BY id DESC LIMIT 1`, id, current.Binding.RunID).Scan(&raw)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		owner = recordedOwner(raw, *current.Executor)
		return nil
	})
	return
}

func recordedOwner(raw string, identity ports.ProcessIdentity) *ports.RuntimeInstance {
	wire, err := record.Decode[struct {
		PID      int     `json:"pid"`
		Birth    string  `json:"startup_identity"`
		Version  string  `json:"version"`
		Schema   int     `json:"schema_version"`
		Handover int     `json:"handover_protocol"`
		Policy   string  `json:"execution_policy"`
		Role     string  `json:"role"`
		Reported float64 `json:"reported_at"`
	}](raw)
	if err != nil || wire.PID != identity.PID || wire.Birth != identity.Birth || identity.PID <= 1 || identity.Birth == "" {
		return nil
	}
	at := record.Time(wire.Reported)
	return &ports.RuntimeInstance{Process: &identity, ObservedAt: &at, State: ports.ObservationUnknown,
		Declaration: ports.RuntimeDeclaration{Role: wire.Role, Version: wire.Version, Schema: wire.Schema, Handover: wire.Handover, Policy: wire.Policy}}
}

// RuntimeIdle reads the same launch, native-input and ACP barriers used by
// PrepareRun. A settled controller alone cannot prove effect quiescence.
func (s *Local) RuntimeIdle(ctx context.Context, id ports.TaskID, expected *ports.RunID) (idle bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		row, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !record.Equal(row.active, expected) {
			return record.Error(ports.ErrBindingChanged)
		}
		err = s.idle(ctx, tx, row)
		idle = err == nil
		if record.Is(err, ports.ErrBusy) || record.Is(err, ports.ErrCleanupBlocked) ||
			record.Is(err, ports.ErrExecutionUnknown) || record.Is(err, ports.ErrInputDeliveryUnknown) ||
			record.Is(err, ports.ErrACPXDeliveryUnknown) {
			return nil
		}
		return err
	})
	return
}
