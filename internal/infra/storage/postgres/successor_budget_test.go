package postgres

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor/node"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A reopened connection has its own policy reload state.
func budgetTestStore(s *Store, pool *pgxpool.Pool) *Store {
	return &Store{Pool: pool, Cluster: s.Cluster, PolicySHA: s.currentPolicySHA(), NodeTokenSHA: s.NodeTokenSHA,
		Policy: s.Policy, Nodes: s.Nodes, Codec: s.Codec, lifecycle: s.lifecycle}
}

func TestSuccessorBudgetLedger(t *testing.T) {
	s, setup := testAuthority(t)
	pool, err := pgxpool.NewWithConfig(setup, s.Pool.Config().Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	peer := budgetTestStore(s, pool)
	// The fixture startup deadline should not cover every ledger scenario.
	ctx := t.Context()
	site := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: "execution-db", Node: ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}}
	successor.Exercise(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	successor.ExerciseReplay(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	successor.ExerciseTransfer(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	successor.ExerciseMembers(t, ctx, s.SuccessorBudgets(), peer.SuccessorBudgets(), site)
	node.Exercise(t, site, func(t *testing.T) (ports.BudgetAuthority, func()) {
		fresh, err := pgxpool.NewWithConfig(t.Context(), s.Pool.Config().Copy())
		if err != nil {
			t.Fatal(err)
		}
		recovered := budgetTestStore(s, fresh)
		return recovered.SuccessorBudgets(), fresh.Close
	})
}
