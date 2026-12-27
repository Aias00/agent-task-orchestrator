package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func validDescendantObservation(v ports.DescendantObservation) bool {
	if v.Task == "" || v.Parent == "" || v.Run == "" || v.Generation < 0 || v.At.IsZero() || len(v.Processes) > ports.MaxObservedDescendants {
		return false
	}
	switch v.Version {
	case 1:
		if v.Start != 0 || v.Leader != nil || v.Executor != nil || v.Reaped || v.NoForks || len(v.Gaps) != 0 {
			return false
		}
	case 2:
		if v.Start <= 0 || v.Leader == nil || v.Leader.PID <= 1 || v.Leader.Birth == "" ||
			v.Executor == nil || v.Executor.PID <= 1 || v.Executor.Birth == "" ||
			v.NoForks && !v.Reaped || !v.Partial && !v.NoForks && len(v.Gaps) > 0 || len(v.Gaps) > 32 {
			return false
		}
	default:
		return false
	}
	seen := make(map[ports.ProcessIdentity]bool, len(v.Processes))
	for _, id := range v.Processes {
		if id.PID <= 1 || id.Birth == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (s *Local) SaveDescendantObservation(ctx context.Context, b ports.RunBinding, child ports.ProcessIdentity, worktree string, v ports.DescendantObservation) error {
	if v.Run != b.RunID || v.Task != b.Task.ID || b.Task.ParentID == nil ||
		*b.Task.ParentID != v.Parent || b.Task.Generation == nil || *b.Task.Generation != v.Generation {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		task, run, err := s.owned(ctx, tx, b, v.Reaped)
		if err != nil {
			return err
		}
		if task.Worktree == nil || task.Worktree.Path != worktree || task.Origin.Kind != "child_task" ||
			run.Child == nil || *run.Child != child || run.Preparation != nil &&
			(run.Preparation.Generation == nil || *run.Preparation.Generation != v.Generation) {
			return record.Error(ports.ErrBindingChanged)
		}
		var admitted bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id IS NULL AND kind='dependency_manifest'
			AND json_extract(detail_json, '$.parent_task_id')=? AND json_extract(detail_json, '$.child_name')=?
			AND json_extract(detail_json, '$.generation')=? AND json_extract(detail_json, '$.worktree')=?)`,
			v.Task, v.Parent, b.Task.ChildName, v.Generation, worktree).Scan(&admitted)
		if err != nil {
			return err
		}
		if !admitted {
			return record.Error(ports.ErrBindingChanged)
		}
		if v.Version == 2 {
			if v.Leader == nil || *v.Leader != child {
				return record.Error(ports.ErrBindingChanged)
			}
			var fingerprint ports.SHA256
			if err := tx.QueryRowContext(ctx, `SELECT id, json_extract(detail_json,'$.process_sha256')
				FROM events WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
				v.Task, v.Run, ports.RunChildStartedEvent).Scan(&v.Start, &fingerprint); err != nil {
				return err
			}
			if fingerprint != contract.RunProcessFingerprint(v.Run, child) {
				return record.Error(ports.ErrBindingChanged)
			}
			v.Executor = run.Executor
		}
		if !validDescendantObservation(v) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		_, err = s.event(ctx, tx, v.Task, &v.Run, ports.DescendantObservationEvent, v)
		return err
	})
}

func (s *Local) ReadDescendantHistory(ctx context.Context, task ports.TaskID, run ports.RunID) (out ports.DescendantHistory, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, kind, detail_json FROM events WHERE task_id=? AND run_id=?
			AND kind IN (?, ?, ?, ?, 'run_prepared', 'run_launch_reserved', 'runtime_run_owner', 'run_settled')
			ORDER BY id`, task, run, ports.RunChildStartedEvent, ports.DescendantObservationEvent,
			ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id ports.EventID
			var kind, raw string
			if err := rows.Scan(&id, &kind, &raw); err != nil {
				return err
			}
			switch kind {
			case "run_prepared":
				out.TerminalInvalid = out.TerminalInvalid || out.Prepared != 0
				out.Prepared = id
			case "run_launch_reserved":
				out.TerminalInvalid = out.TerminalInvalid || out.Reserved != 0
				out.Reserved = id
			case "runtime_run_owner":
				owner, err := record.Decode[struct {
					PID   int    `json:"pid"`
					Birth string `json:"startup_identity"`
					Role  string `json:"role"`
				}](raw)
				out.TerminalInvalid = out.TerminalInvalid || out.Claimed != 0 || err != nil || owner.Role != "executor"
				out.Owner = &ports.ProcessIdentity{PID: owner.PID, Birth: owner.Birth}
				out.Claimed = id
			case "run_settled":
				settled, err := record.Decode[struct {
					Outcome string `json:"outcome"`
				}](raw)
				out.TerminalInvalid = out.TerminalInvalid || out.Settled != 0 || err != nil
				out.Outcome, out.Settled = settled.Outcome, id
			case ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent:
				closed, err := record.Decode[ports.RunProcessEvent](raw)
				out.TerminalInvalid = out.TerminalInvalid || err != nil || kind != ports.RunChildCleanupEvent
				out.Closeouts = append(out.Closeouts, ports.DescendantCloseout{ID: id, Process: closed})
			case ports.RunChildStartedEvent:
				start, err := record.Decode[ports.RunProcessEvent](raw)
				if err != nil || start.Version != 1 || !contract.ValidSHA(start.Fingerprint) {
					out.Invalid = true
					continue
				}
				out.Starts = append(out.Starts, ports.DescendantStart{ID: id, Fingerprint: start.Fingerprint, Scope: start.Scope})
			case ports.DescendantObservationEvent:
				sample, err := record.Decode[ports.DescendantObservation](raw)
				if err != nil || !validDescendantObservation(sample) || sample.Start >= id {
					out.Invalid = true
					continue
				}
				out.Observations = append(out.Observations, sample)
				out.ObservationIDs = append(out.ObservationIDs, id)
			}
		}
		return rows.Err()
	})
	return out, err
}

func (s *Local) ReadDescendantObservation(ctx context.Context, task ports.TaskID, run ports.RunID) (out *ports.DescendantObservation, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
			task, run, ports.DescendantObservationEvent).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		v, err := record.Decode[ports.DescendantObservation](raw)
		if err != nil || !validDescendantObservation(v) {
			return record.Error(ports.ErrStateCorrupt)
		}
		out = &v
		return nil
	})
	return out, err
}
