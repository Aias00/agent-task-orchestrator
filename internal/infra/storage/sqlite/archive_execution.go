package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func validArchiveEvidence(task ports.TaskID, proof *ports.ArchiveExecutionEnd) bool {
	return proof.TaskID == task && contract.ValidID(string(proof.RunID), "run") && contract.ValidSHA(proof.Digest) &&
		proof.Reference == strings.TrimSpace(proof.Reference) && len(proof.Reference) > 0 && len(proof.Reference) <= 2048 &&
		!strings.ContainsAny(proof.Reference, "\n\r\x00") &&
		(proof.State == "completed" || proof.State == "failed" || proof.State == "canceled")
}

func (s *Local) archiveIdle(ctx context.Context, tx *sql.Tx, t taskRow, intent archiveRecord) error {
	return s.checkoutExecutionEnded(ctx, tx, t, intent, false)
}

func (s *Local) checkoutExecutionEnded(ctx context.Context, tx *sql.Tx, t taskRow, intent archiveRecord, ownRemoval bool) error {
	id := t.Summary.Task.ID
	if t.active == nil {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if t.HostGit != nil && t.HostGit.State != ports.EffectApplied && t.HostGit.State != ports.EffectRejected {
		return record.Error(ports.ErrCleanupBlocked)
	}
	var pending bool
	if err := tx.QueryRowContext(ctx, "SELECT (NOT ? AND "+pendingWorktreeRemoval+") OR EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND "+acpUnresolved+`)
		OR EXISTS(SELECT 1 FROM runs WHERE task_id=? AND
			(pid IS NULL AND pid_identity IS NOT NULL OR child_pid IS NULL AND child_pid_identity IS NOT NULL))`,
		ownRemoval, id, id, id).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return record.Error(ports.ErrCleanupBlocked)
	}
	if err := tx.QueryRowContext(ctx, nativePending, id).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return record.Error(ports.ErrInputDeliveryUnknown)
	}

	runs, err := readRows(ctx, tx, func(row scanner) (ports.RunRecord, error) { return scanRun(row, t) },
		"SELECT "+runColumns+" FROM runs WHERE task_id=? ORDER BY id", id)
	if err != nil {
		return err
	}
	activeFound := false
	endedFound := intent.EndedRun == nil
	for _, r := range runs {
		run := r.Binding.RunID
		if !contract.ValidID(string(run), "run") {
			return record.Error(ports.ErrInvalidEvidence)
		}
		active := *t.active == run
		activeFound = activeFound || active
		if r.State != ports.RunSettled || r.FinishedAt == nil {
			return record.Error(ports.ErrBusy)
		}
		// Executor starts and provider children can own independent process
		// groups. A dead leader alone does not prove its group is empty.
		for _, proc := range []*ports.ProcessIdentity{r.Executor, r.Child} {
			if proc != nil {
				if err := archiveProcessExited(ctx, s.inspector, *proc); err != nil {
					return err
				}
			}
		}
		_, launch, _, err := readLaunch(ctx, tx, r)
		if err != nil {
			return err
		}
		if launch.Process != nil && !record.Equal(launch.Process, r.Executor) && !record.Equal(launch.Process, r.Child) {
			if err := archiveProcessExited(ctx, s.inspector, *launch.Process); err != nil {
				return err
			}
		}
		reasonUnknown := r.Reason != nil && unknownArchiveReason(*r.Reason) ||
			r.Outcome == nil || *r.Outcome == "" || unknownArchiveReason(ports.ErrorCode(*r.Outcome)) ||
			active && t.Summary.Blocker != nil && unknownArchiveReason(*t.Summary.Blocker)
		unknown, err := archiveRunUnknown(ctx, tx, id, &run, reasonUnknown)
		if err != nil {
			return err
		}
		if unknown {
			if intent.EndedRun == nil || *intent.EndedRun != run || !contract.ValidSHA(intent.Evidence) {
				return &ports.APIError{Code: ports.ErrExecutionUnknown, TaskID: &id,
					Message: "Archive requires terminal external execution evidence for " + string(run)}
			}
			endedFound = true
		}
	}
	if !activeFound || !endedFound {
		return record.Error(ports.ErrInvalidEvidence)
	}
	// Legacy events without a run binding cannot be reconciled by supplying
	// evidence for an arbitrary run.
	unknown, err := archiveRunUnknown(ctx, tx, id, nil, false)
	if err != nil {
		return err
	}
	if unknown {
		return record.Error(ports.ErrExecutionUnknown)
	}
	return nil
}

func unknownArchiveReason(reason ports.ErrorCode) bool {
	switch strings.ToUpper(string(reason)) {
	case "EXECUTION_UNKNOWN", "DISPATCH_UNKNOWN", "UNKNOWN":
		return true
	default:
		return false
	}
}

func archiveRunUnknown(ctx context.Context, tx *sql.Tx, task ports.TaskID, run *ports.RunID, reasonUnknown bool) (unknown bool, err error) {
	err = tx.QueryRowContext(ctx, `WITH history AS (
		SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id IS ?
	), worker AS (
		SELECT kind,detail_json FROM history WHERE kind IN ('worker_dispatch_open','worker_dispatch_resolved','worker_failure_evidence')
		ORDER BY id DESC LIMIT 1
	), verification AS (
		SELECT kind,detail_json FROM history WHERE kind IN ('verification_dispatch_open','verification_dispatch_resolved')
		ORDER BY id DESC LIMIT 1
	)
	SELECT
		COALESCE((SELECT CASE kind WHEN 'worker_dispatch_open' THEN 1
			WHEN 'worker_failure_evidence' THEN COALESCE(json_extract(detail_json,'$.execution')='unknown',1)
			ELSE COALESCE(json_extract(detail_json,'$.state')='unknown',0) END FROM worker),
			EXISTS(SELECT 1 FROM history e WHERE e.kind='worker_started' AND NOT EXISTS(
				SELECT 1 FROM history f WHERE f.id>e.id AND f.kind='worker_finished'))) OR
		COALESCE((SELECT kind='verification_dispatch_open' OR COALESCE(json_extract(detail_json,'$.state')='unknown',0)
			FROM verification),0) OR
		EXISTS(SELECT 1 FROM history e WHERE e.kind='run_launch_reserved' AND NOT EXISTS(
			SELECT 1 FROM history f WHERE f.id>e.id AND (f.kind IN ('runtime_run_owner','run_launch_reconciled')
			OR f.kind='run_launch_settled' AND json_extract(f.detail_json,'$.State')='not_issued'))) OR
		(? AND NOT EXISTS(SELECT 1 FROM history WHERE kind='runtime_reconciliation'
			AND json_extract(detail_json,'$.task_id')=? AND json_extract(detail_json,'$.run_id') IS ?
			AND json_extract(detail_json,'$.state')='operator_reconciled'
			AND length(json_extract(detail_json,'$.evidence_sha256'))=64))`,
		task, run, reasonUnknown, task, run).Scan(&unknown)
	return unknown, err
}

// A recycled PID that now leads a new process group proves the previous
// group ID is no longer in use. No signal is sent to the replacement.
func archiveProcessExited(ctx context.Context, inspector ports.ProcessInspector, id ports.ProcessIdentity) error {
	if !contract.ValidSHA(ports.SHA256(id.Birth)) {
		return record.Error(ports.ErrCleanupBlocked)
	}
	if inspector != nil && id.PID > 1 {
		obs, err := inspector.Inspect(ctx, id)
		if err == nil && obs.Identity == id && obs.Disposition == ports.ProcessOther && obs.GroupID != nil && *obs.GroupID == id.PID {
			return nil
		}
	}
	return witnessedExit(ctx, inspector, id, id.PID)
}
