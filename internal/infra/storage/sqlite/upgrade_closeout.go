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

func (s *Local) VerifyUpgradeCloseout(ctx context.Context, requests *Requests, parents *Parents, report ports.RuntimeReport, review UpgradeCloseout) error {
	if len(review.Items) == 0 || review.RecordedAt.IsZero() || review.RecordedAt.After(time.Now()) || !contract.ValidSHA(review.EvidenceSHA) ||
		len(report.ActiveRuns) != 0 || len(report.PendingCommands) != 0 {
		return closeoutMismatch("invalid review time, missing evidence, or active work")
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
	if err := s.verifyReviewedRuns(ctx, review, cutoff, observed); err != nil {
		return err
	}
	for _, count := range observed {
		if count != 0 {
			return closeoutMismatch("runtime incident inventory differs")
		}
	}
	if parents != nil {
		return parents.read(ctx, func(tx *sql.Tx) error {
			var pending bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflows WHERE status NOT IN ('completed','stopped'))").Scan(&pending); err != nil {
				return err
			}
			if pending {
				return closeoutMismatch("a workflow is nonterminal")
			}
			return nil
		})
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

func (s *Local) verifyReviewedRuns(ctx context.Context, review UpgradeCloseout, cutoff float64, observed map[upgradeIncident]int) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		var unsettled bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM runs WHERE phase<>'settled')").Scan(&unsettled); err != nil {
			return err
		}
		if unsettled {
			return closeoutMismatch("a run is unsettled")
		}
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT child_pid FROM runs WHERE child_pid IS NOT NULL")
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
