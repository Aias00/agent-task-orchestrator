package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"golang.org/x/sys/unix"
)

// UpgradeCloseout records an operator's disposition separately from transport and execution receipts.
type UpgradeCloseout struct {
	RecordedAt   time.Time    `json:"recorded_at"`
	EvidenceFile string       `json:"evidence_file"`
	EvidenceSHA  ports.SHA256 `json:"evidence_sha256"`
	Items        []struct {
		Disposition  string       `json:"operator_disposition"`
		Task         ports.TaskID `json:"task_id"`
		Run          ports.RunID  `json:"run_id"`
		Effect       string       `json:"ato_disposition"`
		Operation    string       `json:"operation"`
		Key          ports.SHA256 `json:"key_sha256"`
		Args         ports.SHA256 `json:"arguments_sha256"`
		JournalState string       `json:"ato_journal_state"`
	} `json:"items"`
}

type upgradeIncident struct {
	task      ports.TaskID
	run       ports.RunID
	reason    ports.ErrorCode
	operation string
}

func closeoutMismatch(reason string) error {
	return &ports.APIError{Code: ports.ErrRuntimeHandoverIncompatible, Message: "Upgrade closeout mismatch: " + reason}
}

// VerifyUpgradeRuns keeps the existing executor in charge of each admitted
// run. The observer can restart without claiming or replaying that run.
func (s *Local) VerifyUpgradeRuns(ctx context.Context, report ports.RuntimeReport) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		return verifyUpgradeRuns(ctx, tx, report)
	})
}

func verifyUpgradeRuns(ctx context.Context, tx *sql.Tx, report ports.RuntimeReport) error {
	incompatible := func(id ports.TaskID) error {
		return &ports.APIError{Code: ports.ErrRuntimeHandoverIncompatible, TaskID: &id,
			Message: "Cannot verify a compatible live executor for the active run. Inspect system runtime-status."}
	}
	owners := make(map[ports.RunID]ports.RuntimeRunOwner, len(report.RunOwners))
	for _, owner := range report.RunOwners {
		r := owner.Runtime
		d := r.Declaration
		if _, duplicate := owners[owner.RunID]; duplicate || !r.Current || r.State != ports.ObservationWitnessed ||
			r.Process == nil || r.Process.PID <= 1 || r.Process.Birth == "" || d.Role != "executor" || d.Version == "" ||
			d.Schema != ports.LocalSchemaVersion || d.Handover != ports.RuntimeHandoverVersion || d.Policy != ports.ObserverOnly {
			return incompatible(owner.TaskID)
		}
		owners[owner.RunID] = owner
	}
	if len(owners) != len(report.ActiveRuns) {
		return &ports.APIError{Code: ports.ErrRuntimeHandoverIncompatible, Message: "Incomplete active run ownership. Inspect system runtime-status."}
	}
	for _, run := range report.ActiveRuns {
		owner, ok := owners[run.Binding.RunID]
		if !ok || owner.TaskID != run.Binding.Task.ID || run.State != ports.RunRunning || run.Stop ||
			run.Executor == nil || *run.Executor != *owner.Runtime.Process || run.Launch != nil && !run.Launch.Claimed {
			return incompatible(run.Binding.Task.ID)
		}
	}
	// RuntimeStatus walks tasks individually. An orphaned launch, a changed
	// owner or another admission outside that snapshot must not slip through.
	// A run that completed during inspection no longer needs a live owner.
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.task_id,coalesce(r.pid,0),coalesce(r.pid_identity,''),
		coalesce(r.phase='running' AND t.active_run_id=r.id AND t.status='running' AND t.stop_requested=0,0)
		FROM runs r LEFT JOIN tasks t ON t.id=r.task_id WHERE r.phase<>'settled'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id ports.RunID
		var task ports.TaskID
		var executor ports.ProcessIdentity
		var current bool
		if err := rows.Scan(&id, &task, &executor.PID, &executor.Birth, &current); err != nil {
			return err
		}
		owner, ok := owners[id]
		if !ok || !current || task != owner.TaskID || executor != *owner.Runtime.Process {
			return incompatible(task)
		}
	}
	return rows.Err()
}

func (s *Local) VerifyUpgradeCloseout(ctx context.Context, requests *Requests, report ports.RuntimeReport, review UpgradeCloseout) error {
	if len(review.Items) == 0 || review.RecordedAt.IsZero() || review.RecordedAt.After(time.Now()) || !contract.ValidSHA(review.EvidenceSHA) ||
		len(report.PendingCommands) != 0 {
		return closeoutMismatch("invalid review time, missing evidence, or pending commands")
	}
	observed := map[upgradeIncident]int{}
	recordIncident := func(item ports.Incident) error {
		key := upgradeIncident{task: item.Ref.TaskID, reason: item.Reason}
		if item.Ref.RunID != nil {
			key.run = *item.Ref.RunID
		}
		if item.Reason == ports.ErrRequestUnresolved {
			var d struct{ Operation string }
			if json.Unmarshal(item.Detail, &d) != nil || d.Operation == "" {
				return closeoutMismatch("missing request operation in runtime status")
			}
			key.operation = d.Operation
		}
		observed[key]++
		return nil
	}
	for _, item := range report.Unresolved {
		if err := recordIncident(item); err != nil {
			return err
		}
	}
	for _, item := range report.HistoricalUnresolved {
		if err := recordIncident(item); err != nil {
			return err
		}
	}
	cutoff := record.Unix(review.RecordedAt)
	if err := requests.verifyReviewedRequests(ctx, review, cutoff, observed); err != nil {
		return err
	}
	if err := s.verifyReviewedRuns(ctx, report, review, cutoff, observed); err != nil {
		return err
	}
	for _, count := range observed {
		if count != 0 {
			return closeoutMismatch("runtime incident inventory differs")
		}
	}
	return nil
}

func (requests *Requests) verifyReviewedRequests(ctx context.Context, review UpgradeCloseout, cutoff float64, observed map[upgradeIncident]int) error {
	seenRequests := map[ports.SHA256]bool{}
	return requests.read(ctx, func(tx *sql.Tx) error {
		for _, item := range review.Items {
			if item.Disposition != "closed_after_review" || !contract.ValidID(string(item.Task), "task") {
				return closeoutMismatch("item is not a reviewed task")
			}
			if item.Operation == "" {
				continue
			}
			if item.Run != "" || item.Effect != "" || item.JournalState != "unresolved" || !contract.ValidSHA(item.Key) || !contract.ValidSHA(item.Args) || seenRequests[item.Key] {
				return closeoutMismatch("invalid or duplicate request identity")
			}
			var matches bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM requests
				WHERE principal='@local' AND key_hash=? AND args_hash=? AND operation=? AND task_id=?
				AND state='unresolved' AND result_json IS NULL AND created_at<=?)`, item.Key, item.Args, item.Operation, item.Task, cutoff).Scan(&matches)
			if err != nil {
				return err
			}
			if !matches {
				return closeoutMismatch("original request receipt differs")
			}
			seenRequests[item.Key] = true
			observed[upgradeIncident{task: item.Task, reason: ports.ErrRequestUnresolved, operation: item.Operation}]--
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM requests WHERE state<>'complete'").Scan(&count); err != nil {
			return err
		}
		if count != len(seenRequests) {
			return closeoutMismatch("request journal contains unreviewed entries")
		}
		return nil
	})
}

func (s *Local) verifyReviewedRuns(ctx context.Context, report ports.RuntimeReport, review UpgradeCloseout, cutoff float64, observed map[upgradeIncident]int) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		if err := verifyUpgradeRuns(ctx, tx, report); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT child_pid FROM runs WHERE phase='settled' AND child_pid IS NOT NULL")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pid int
			if err := rows.Scan(&pid); err != nil {
				return err
			}
			if pid <= 1 || unix.Kill(pid, 0) != unix.ESRCH || unix.Kill(-pid, 0) != unix.ESRCH {
				return closeoutMismatch("a historical child PID or process group is present")
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		seenRuns := map[ports.TaskID]bool{}
		for _, item := range review.Items {
			if item.Operation != "" {
				continue
			}
			if !contract.ValidID(string(item.Run), "run") || seenRuns[item.Task] || item.Key != "" || item.Args != "" || item.JournalState != "" {
				return closeoutMismatch("invalid or duplicate task/run identity")
			}
			seenRuns[item.Task] = true
			status := "completed"
			switch item.Effect {
			case "stopped_after_reconciliation":
				status = "stopped"
				var receipt bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events
					WHERE task_id=? AND run_id=? AND kind='runtime_reconciliation'
					AND json_extract(detail_json,'$.evidence_sha256')=? AND created_at<=?)`, item.Task, item.Run, review.EvidenceSHA, cutoff).Scan(&receipt)
				if err != nil {
					return err
				}
				if !receipt {
					return closeoutMismatch("original reconciliation receipt differs")
				}
			case string(ports.ErrExecutionUnknown), string(ports.ErrCleanupBlocked):
				observed[upgradeIncident{task: item.Task, run: item.Run, reason: ports.ErrorCode(item.Effect)}]--
			default:
				return closeoutMismatch("unsupported disposition")
			}
			var matches bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks
				WHERE id=? AND status=? AND active_run_id=? AND updated_at<=?
				AND NOT EXISTS(SELECT 1 FROM events WHERE task_id=? AND created_at>?
				AND NOT (?='stopped' AND kind IN ('notification_dispatch_intent','notification_sent'))))`, item.Task, status, item.Run, cutoff, item.Task, cutoff, status).Scan(&matches)
			if err != nil {
				return err
			}
			if !matches {
				return closeoutMismatch("task state, run, or history changed after review")
			}
		}
		return nil
	})
}
