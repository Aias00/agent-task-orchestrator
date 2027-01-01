package postgres

import (
	"os"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSuccessorControllerPrivileges(t *testing.T) {
	s, ctx := testAuthority(t)
	raw, err := os.ReadFile("../../../../examples/deploy/postgres/least-privilege-roles.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, sql, ok := strings.Cut(string(raw), "-- Successor authority (schema 9).")
	if !ok {
		t.Fatal("missing controller grants")
	}
	_, sql, _ = strings.Cut(sql, "\n")
	sql, _, ok = strings.Cut(sql, "-- End successor authority.")
	if !ok {
		t.Fatal("missing ACL boundary")
	}
	if _, err = s.Pool.Exec(ctx, `CREATE ROLE ato_controller;
GRANT USAGE ON SCHEMA ato_cluster TO ato_controller;
GRANT SELECT ON ato_cluster.meta, ato_cluster.nodes TO ato_controller;
`+sql); err != nil {
		t.Fatal(err)
	}
	cfg := s.Pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["role"] = "ato_controller"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	controller := *s
	controller.Pool = pool
	site := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: "execution-db", Node: ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}}
	ledger := controller.SuccessorBudgets()
	successor.Exercise(t, ctx, ledger, ledger, site)
	successor.ExerciseTransfer(t, ctx, ledger, ledger, site)
	successor.ExerciseMembers(t, ctx, ledger, ledger, site)
	for _, statement := range []string{"DELETE FROM ato_cluster.budget_group WHERE false", "UPDATE ato_cluster.budget_contract SET digest=digest WHERE false", "INSERT INTO ato_cluster.budget_delivery DEFAULT VALUES", "UPDATE ato_cluster.budget_group SET history=history WHERE false"} {
		if _, err := pool.Exec(ctx, statement); err == nil || !strings.Contains(err.Error(), "42501") {
			t.Fatalf("expected permission denial for %s: %v", statement, err)
		}
	}
}
