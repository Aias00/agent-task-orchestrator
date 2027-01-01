package postgres

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor/node"
)

// The fixture creates execution generations directly in its SQLite journal.
// Only parent placement is synthetic. The controller transport, live node
// binding, execution journal, and PostgreSQL ledger are real.
type budgetProxyFixture struct{ *Store }

func (b budgetProxyFixture) ClusterID() ports.ClusterID { return b.Cluster }

func (b budgetProxyFixture) Close() error { return nil }

func (b budgetProxyFixture) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	n := ports.NodeID("node")
	ch := ports.TaskBinding{ID: record.StableTaskID(id, "budget"), Kind: ports.ChildTask, ChildName: "budget", ParentID: &id}
	return ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{{Name: "budget", Execution: &n}}}, Children: []ports.ChildSnapshot{{Task: ch, Generation: 2}}}, nil
}

type proxyExecutionLedger struct {
	ports.BudgetAuthority
	controller ports.BudgetAuthority
}

func (l proxyExecutionLedger) SeedBudget(ctx context.Context, h ports.BudgetHistory) (ports.BudgetSnapshot, error) {
	return l.controller.SeedBudget(ctx, h)
}

func (l proxyExecutionLedger) ApplyBudgetEvent(ctx context.Context, e ports.BudgetEvent) (ports.BudgetDecision, error) {
	if e.Step == ports.BudgetAdvance {
		return l.controller.ApplyBudgetEvent(ctx, e)
	}
	return l.BudgetAuthority.ApplyBudgetEvent(ctx, e)
}

func TestSuccessorBudgetNodeProxy(t *testing.T) {
	s, _ := testAuthority(t)
	site := ports.ExecutionSite{Authority: ports.ClusterAuthority, Instance: "execution-db", Node: ports.NodeBinding{Cluster: s.Cluster, Node: "node", Instance: "fixture-node"}}
	server := httptest.NewUnstartedServer(nil)
	token := "synthetic-node-token"
	proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{
		Backend: budgetProxyFixture{s}, BudgetGrants: &cluster.Grants{Authority: s},
		NodeTokens: map[ports.NodeID]string{"node": token}, AllowedHosts: map[string]bool{server.Listener.Addr().String(): true},
	})
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	defer proxy.Close()
	server.Config.Handler = http.StripPrefix("/cluster", proxy)
	server.Start()
	defer server.Close()
	node.Exercise(t, site, func(t *testing.T) (ports.BudgetAuthority, func()) {
		c, err := cluster.NewBudgetProxyClient(cluster.NodeProxyClientConfig{
			Cluster: s.Cluster, Node: "node", Token: token, AllowHTTP: true, ControllerURL: server.URL + "/cluster",
		})
		if err != nil {
			t.Fatal(err)
		}
		return proxyExecutionLedger{c.ExecutionBudget(site.Node), s.SuccessorBudgets()}, func() { c.Close() }
	})
}
