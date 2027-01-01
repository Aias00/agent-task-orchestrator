package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/budget"
)

// BudgetQuery joins an already owned write transaction. In particular the
// local execution writer need not call back into another immediate writer.
func BudgetQuery(ctx context.Context, tx *sql.Tx) budget.BudgetQuery {
	return budget.BudgetQuery{
		Exec: func(query string, args ...any) (int64, error) {
			result, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return 0, err
			}
			return result.RowsAffected()
		},
		Row: func(query string, args ...any) interface{ Scan(...any) error } {
			return tx.QueryRowContext(ctx, query, args...)
		},
	}
}

func (db *database) budgets(workflow bool, instance ports.InstanceID) ports.BudgetAuthority {
	return budget.BudgetLedger{Run: func(ctx context.Context, write bool, action func(budget.BudgetQuery) error) error {
		run := db.read
		if write {
			run = db.write
		}
		apply := func(tx *sql.Tx) error {
			q := BudgetQuery(ctx, tx)
			q.Workflow = &workflow
			q.Instance = instance
			return action(q)
		}
		if f, ok := ctx.Value(launchBudgetKey{}).(*launchBudgetFence); ok && workflow && f.db == db {
			if err := apply(f.tx); err != nil {
				return mapError(err)
			}
			if write {
				if err := f.tx.Commit(); err != nil {
					return mapError(err)
				}
				return f.acquire(ctx)
			}
			return nil
		}
		return run(ctx, apply)
	}}
}

func (s *Local) SuccessorBudgets() ports.BudgetAuthority   { return s.budgets(false, s.instance) }
func (s *Parents) SuccessorBudgets() ports.BudgetAuthority { return s.budgets(true, "") }
