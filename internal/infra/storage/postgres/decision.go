package postgres

import (
	"context"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

// ReadSettledDecision uses only acknowledged business results. A queued
// command or transport acknowledgement without a decision carries no receipt.
func (s *Store) ReadSettledDecision(ctx context.Context, id ports.TaskID, parentID *ports.TaskID, occurrence string) (out *ports.DecisionReceipt, err error) {
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		var raw []byte
		var err error
		if parentID == nil {
			err = tx.QueryRow(ctx, `SELECT result#>'{data,Detail,decision}' FROM ato_cluster.commands
				WHERE task_id=$1 AND state='acknowledged' AND kind IN ('answer','accept')
				AND result#>>'{data,Detail,decision,occurrence,occurrence_id}'=$2 ORDER BY seq LIMIT 1`, id, occurrence).Scan(&raw)
		} else {
			err = tx.QueryRow(ctx, `SELECT result#>'{data,Detail,decision}' FROM ato_cluster.workflow_commands
				WHERE workflow_id=$1 AND state='acknowledged' AND operation='answer'
				AND result#>>'{data,Task,ID}'=$2 AND result#>>'{data,Detail,decision,occurrence,occurrence_id}'=$3 ORDER BY seq LIMIT 1`,
				*parentID, id, occurrence).Scan(&raw)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out, err = record.Decode[*ports.DecisionReceipt](string(raw))
		return err
	})
	return
}

// A bound accept carries the pinned product in the node command. Older node
// writers reject product_id on standalone accepts, so a rollback cannot turn
// a previously issued occurrence into an unbound approval.
func (s *Store) bindStandaloneDecision(ctx context.Context, tx pgx.Tx, t clusterRow, args map[string]ports.JSONDocument) error {
	occurrence := record.Get[string](args, "occurrence_id")
	if occurrence == "" || record.Get[ports.ProductID](args, "product_id") != "" {
		return record.BindStandaloneAcceptance(t.ClusterTask, args)
	}
	var snapshot *ports.DecisionOccurrence
	if len(t.snapshot) != 0 {
		fields, err := record.Decode[record.Object](string(t.snapshot))
		if err != nil {
			return err
		}
		snapshot = record.Get[*ports.DecisionOccurrence](fields, "acceptance_occurrence")
	}
	if t.Status == "completed" && snapshot != nil && snapshot.ID == occurrence && snapshot.ProductID != "" {
		return record.Object(args).Set("product_id", snapshot.ProductID)
	}
	var product ports.ProductID
	err := tx.QueryRow(ctx, `SELECT result#>>'{data,Detail,decision,occurrence,product_id}' FROM ato_cluster.commands
		WHERE task_id=$1 AND kind='accept' AND state='acknowledged'
		AND result#>>'{data,Detail,decision,occurrence,occurrence_id}'=$2 ORDER BY seq LIMIT 1`, t.Task.ID, occurrence).Scan(&product)
	if errors.Is(err, pgx.ErrNoRows) {
		return record.Error(ports.ErrProductChanged)
	}
	if err != nil {
		return err
	}
	return record.Object(args).Set("product_id", product)
}
