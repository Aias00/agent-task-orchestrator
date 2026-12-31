package postgres

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor/node"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSuccessorBudgetLedger(t *testing.T) {
	s, ctx := testAuthority(t)
	peer := *s
	pool, err := pgxpool.NewWithConfig(ctx, s.Pool.Config().Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	peer.Pool = pool
	site := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: "execution-db", Node: ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}}
	successor.Exercise(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	successor.ExerciseReplay(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	successor.ExerciseTransfer(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	successor.ExerciseMembers(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	node.Exercise(t, site, func(t *testing.T) (ports.BudgetAuthority, func()) {
		recovered := *s
		fresh, err := pgxpool.NewWithConfig(t.Context(), s.Pool.Config().Copy())
		if err != nil {
			t.Fatal(err)
		}
		recovered.Pool = fresh
		return recovered.SuccessorBudgets(), fresh.Close
	})
}
