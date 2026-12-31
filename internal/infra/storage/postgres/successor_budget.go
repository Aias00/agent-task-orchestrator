package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
	"github.com/jackc/pgx/v5"
)

// BudgetQuery runs after the task or parent fence in the same transaction.
func (s *Store) BudgetQuery(ctx context.Context, tx pgx.Tx) budget.BudgetQuery {
	return budget.BudgetQuery{
		Cluster: s.Cluster, Lock: " FOR UPDATE",
		Exec: func(query string, args ...any) (int64, error) {
			result, err := tx.Exec(ctx, budget.ClusterBudgetSQL(query), args...)
			return result.RowsAffected(), err
		},
		Row: func(query string, args ...any) interface{ Scan(...any) error } {
			return tx.QueryRow(ctx, budget.ClusterBudgetSQL(query), args...)
		},
	}
}

func (s *Store) SuccessorBudgets() ports.BudgetAuthority {
	return budget.BudgetLedger{Run: func(ctx context.Context, write bool, action func(budget.BudgetQuery) error) error {
		return s.tx(ctx, !write, true, func(tx pgx.Tx) error {
			return action(s.BudgetQuery(ctx, tx))
		})
	}}
}
