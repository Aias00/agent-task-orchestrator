package integrationtests

import (
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func successorProxy(t *testing.T, s *postgres.Store, g cluster.Grants, b ports.NodeBinding) runtime.BudgetClient {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{
		Backend: host.WrapPostgresNodeAuthority(s), BudgetGrants: &g, NodeTokens: map[ports.NodeID]string{b.Node: fixtureNodeToken}, AllowedHosts: map[string]bool{server.Listener.Addr().String(): true}})
	must(t, err)
	t.Cleanup(func() { proxy.Close() })
	server.Config.Handler = proxy
	server.Start()
	c, err := cluster.NewBudgetProxyClient(cluster.NodeProxyClientConfig{Cluster: b.Cluster, Node: b.Node, Token: fixtureNodeToken, ControllerURL: server.URL, AllowHTTP: true})
	must(t, err)
	t.Cleanup(func() { c.Close() })
	return c.ExecutionBudget(b)
}
