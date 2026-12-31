package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type launchEvents struct {
	reservation *string
	settlement  *string
	claimed     bool
}

func (e launchEvents) decode() (*storedLaunch, ports.LaunchReceipt, bool, error) {
	var receipt ports.LaunchReceipt
	if e.reservation == nil {
		return nil, receipt, false, nil
	}
	intent, err := record.Decode[storedLaunch](*e.reservation)
	if err != nil {
		return nil, receipt, false, err
	}
	if e.settlement != nil {
		receipt, err = record.Decode[ports.LaunchReceipt](*e.settlement)
	}
	return &intent, receipt, e.claimed, err
}

func readLaunch(ctx context.Context, tx *sql.Tx, r ports.RunRecord) (*storedLaunch, ports.LaunchReceipt, bool, error) {
	var evidence launchEvents
	err := tx.QueryRowContext(ctx, `SELECT reservation.detail_json,
		(SELECT detail_json FROM events WHERE task_id=?1 AND run_id=?2 AND kind='run_launch_settled' ORDER BY id DESC LIMIT 1),
		EXISTS(SELECT 1 FROM events WHERE task_id=?1 AND run_id=?2 AND kind='runtime_run_owner')
		FROM (SELECT detail_json FROM events WHERE task_id=?1 AND run_id=?2 AND kind='run_launch_reserved' ORDER BY id DESC LIMIT 1) reservation`,
		r.Binding.Task.ID, r.Binding.RunID).Scan(&evidence.reservation, &evidence.settlement, &evidence.claimed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, ports.LaunchReceipt{}, false, err
	}
	return evidence.decode()
}

func applyRunPreparation(r *ports.RunRecord, raw *string) error {
	if raw == nil {
		return nil
	}
	mode, err := record.Decode[ports.RunPreparationMode](*raw)
	if err == nil {
		r.Preparation = &mode
	}
	return err
}

func applyRunLaunch(r *ports.RunRecord, intent *storedLaunch, receipt ports.LaunchReceipt, claimed bool) {
	if intent == nil {
		return
	}
	b := r.Binding
	b.Owner, b.OwnerEpoch = intent.Owner, intent.Epoch
	r.Launch = &ports.LaunchObservation{Intent: ports.LaunchIntent{Run: b, Spec: intent.Spec, Token: intent.Token, Launcher: intent.Launcher},
		Receipt: receipt, Claimed: claimed}
}

func readRunEvidence(ctx context.Context, tx *sql.Tx, r *ports.RunRecord) error {
	var raw *string
	err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared' ORDER BY id DESC LIMIT 1`,
		r.Binding.Task.ID, r.Binding.RunID).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := applyRunPreparation(r, raw); err != nil {
		return err
	}
	intent, receipt, claimed, err := readLaunch(ctx, tx, *r)
	applyRunLaunch(r, intent, receipt, claimed)
	if err != nil {
		return err
	}
	return loadBudgetPreparation(ctx, tx, r)
}

// Scan the task's event range once, then fetch only the newest payload of each kind by event ID.
const runListEvidenceSQL = `SELECT evidence.run_id, prepared.detail_json, reserved.detail_json, settled.detail_json, evidence.claimed
	FROM (
		SELECT run_id,
			MAX(CASE WHEN kind='run_prepared' THEN id END) AS preparation_id,
			MAX(CASE WHEN kind='run_launch_reserved' THEN id END) AS reservation_id,
			MAX(CASE WHEN kind='run_launch_settled' THEN id END) AS settlement_id,
			MAX(kind='runtime_run_owner') AS claimed
		FROM events WHERE task_id=? AND run_id IS NOT NULL
			AND kind IN ('run_prepared','run_launch_reserved','run_launch_settled','runtime_run_owner')
		GROUP BY run_id
	) AS evidence
	LEFT JOIN events AS prepared ON prepared.id=evidence.preparation_id
	LEFT JOIN events AS reserved ON reserved.id=evidence.reservation_id
	LEFT JOIN events AS settled ON settled.id=evidence.settlement_id`

func readRunListEvidence(ctx context.Context, tx *sql.Tx, task ports.TaskID, runs []ports.RunRecord) error {
	byID := make(map[ports.RunID]*ports.RunRecord, len(runs))
	for i := range runs {
		byID[runs[i].Binding.RunID] = &runs[i]
	}
	rows, err := tx.QueryContext(ctx, runListEvidenceSQL, task)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id ports.RunID
		var preparation *string
		var evidence launchEvents
		if err := rows.Scan(&id, &preparation, &evidence.reservation, &evidence.settlement, &evidence.claimed); err != nil {
			return err
		}
		r := byID[id]
		if r == nil {
			continue
		}
		if err := applyRunPreparation(r, preparation); err != nil {
			return err
		}
		intent, receipt, claimed, err := evidence.decode()
		if err != nil {
			return err
		}
		applyRunLaunch(r, intent, receipt, claimed)
	}
	return rows.Err()
}
