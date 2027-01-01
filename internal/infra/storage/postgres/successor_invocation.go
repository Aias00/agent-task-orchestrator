package postgres

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/jackc/pgx/v5"
)

// Read the invocation identity and source under the same live ledger lock.
// Node callers only receive references filtered by the controller.
func (s *Store) SuccessorInvocation(ctx context.Context, r ports.BudgetRun) (identity task.SuccessorIdentity, seal task.TakeoverSeal, err error) {
	err = s.tx(ctx, false, true, func(tx pgx.Tx) error {
		q := s.BudgetQuery(ctx, tx)
		if _, e := q.LiveBudget(r); e != nil {
			return e
		}
		loc := r.Head.Location
		var e error
		identity, e = q.PredecessorIdentity(loc)
		if e != nil {
			return e
		}
		if loc.Key.Parent == "" || identity.Subject.Generation != nil && *identity.Subject.Generation+1 == loc.Key.Generation {
			seal, _, e = q.PredecessorSeal(loc)
		}
		return e
	})
	return
}
