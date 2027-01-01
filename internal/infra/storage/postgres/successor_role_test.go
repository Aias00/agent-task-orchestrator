package postgres

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

func TestSuccessorControllerPrivileges(t *testing.T) {
	s, setup := testAuthority(t)
	applyProvisioningACL(t, setup, s)
	controller := provisioningRole(t, setup, s, "ato_controller")
	node := provisioningRole(t, setup, s, "ato_node")
	if _, err := node.Pool.Exec(setup, "SELECT 1 FROM ato_cluster.budget_group WHERE false"); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Fatalf("unexpected node access: %v", err)
	}
	// The fixture startup deadline should not cover every ledger scenario.
	ctx := t.Context()
	site := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: "execution-db", Node: ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}}
	ledger := controller.SuccessorBudgets()
	successor.Exercise(t, ctx, ledger, ledger, site)
	successor.ExerciseTransfer(t, ctx, ledger, ledger, site)
	successor.ExerciseMembers(t, ctx, ledger, ledger, site)
	for _, statement := range []string{"SELECT 1 FROM ato_cluster.budget_delivery WHERE false", "DELETE FROM ato_cluster.budget_group WHERE false", "UPDATE ato_cluster.budget_contract SET digest=digest WHERE false", "INSERT INTO ato_cluster.budget_delivery DEFAULT VALUES", "UPDATE ato_cluster.budget_group SET history=history WHERE false"} {
		if _, err := controller.Pool.Exec(ctx, statement); err == nil || !strings.Contains(err.Error(), "42501") {
			t.Fatalf("expected permission denial for %s: %v", statement, err)
		}
	}
}
