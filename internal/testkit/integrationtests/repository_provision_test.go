package integrationtests

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
)

type provisionNodeFixture struct {
	ports.NodeRPC
	root  string
	calls int
}

func (f *provisionNodeFixture) ProvisionRepository(_ context.Context, _ ports.NodeBinding, q ports.ManagedRepository) (ports.Repository, error) {
	f.calls++
	root := filepath.Join(f.root, string(q.Alias))
	return ports.Repository{Alias: q.Alias, Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}, nil
}

func TestRepositoryProvisionControllerGrantAndReplay(t *testing.T) {
	pool, ctx := privatePostgres(t)
	node := ports.NodeBinding{Cluster: "fixture", Node: "edge", Instance: "fixture-node"}
	token := contract.SHA256([]byte("fixture-node-token"))
	known := ports.Repository{Alias: "existing", Root: "/existing", Key: "/existing/.git"}
	config := postgres.NodeConfig{Capacity: 2, Repositories: []ports.RepoAlias{known.Alias}, TokenSHA: token}
	managed := map[ports.NodeID]bool{node.Node: true}
	scopes := map[ports.Scope]bool{ports.ScopeControl: true, ports.ScopeMaintain: true, ports.ScopeRead: true}
	policy, err := contract.Encode(map[string]any{
		"nodes": map[ports.NodeID]any{node.Node: map[string]any{
			"capacity": config.Capacity, "repositories": config.Repositories, "token_sha256": config.TokenSHA,
		}},
		"principals": map[string]any{
			"operator": map[string]any{"managed_repository_nodes": managed, "scopes": []string{"control", "maintain", "read"}},
			"tenant":   map[string]any{"grants": map[ports.NodeID][]ports.RepoAlias{node.Node: {known.Alias}}, "scopes": []string{"read"}},
		},
	})
	must(t, err)
	store := &postgres.Store{Pool: pool, Cluster: node.Cluster, Policy: policy, PolicySHA: contract.SHA256(policy),
		Nodes: map[ports.NodeID]postgres.NodeConfig{node.Node: config}, Codec: contract.Codec{}}
	_, err = store.Initialize(ctx)
	must(t, err)
	heartbeat := func() {
		now := time.Now().UTC()
		must(t, store.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: node, Capacity: 2, Ready: true,
			Repositories: config.Repositories, ObservedAt: &now}, []ports.Repository{known}, token))
	}
	heartbeat()
	rpc := &provisionNodeFixture{root: t.TempDir()}
	auth := cluster.Grants{Authority: store, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		"operator": {Scopes: scopes, ManagedNodes: managed},
		"tenant":   {Scopes: scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {known.Alias: true}}},
	}}
	svc := cluster.Service{Authority: store, Auth: auth, NodesRPC: rpc}
	operator := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginREST, Principal: "operator"}
	tenant := operator
	tenant.Principal = "tenant"
	q := ports.RepositoryProvision{Node: node.Node, Key: "provision-1", Remote: "https://example.invalid/org/one.git"}
	_, err = svc.ProvisionRepository(ctx, tenant, q)
	requireCode(t, err, ports.ErrForbidden)
	got, err := svc.ProvisionRepository(ctx, operator, q)
	must(t, err)
	replay, err := svc.ProvisionRepository(ctx, operator, q)
	must(t, err)
	if replay != got || rpc.calls != 1 {
		t.Fatalf("registration replay triggered %d calls", rpc.calls)
	}
	changed := q
	changed.Remote = "https://example.invalid/org/two.git"
	_, err = svc.ProvisionRepository(ctx, operator, changed)
	requireCode(t, err, ports.ErrRequestConflict)

	// Rebinding from the node after restart only supplies its static aliases.
	heartbeat()
	visible, err := svc.Repositories(ctx, operator)
	must(t, err)
	if len(visible) != 1 || visible[0] != got.Alias {
		t.Fatalf("unexpected operator grants: %v", visible)
	}
	visible, err = svc.Repositories(ctx, tenant)
	must(t, err)
	if len(visible) != 1 || visible[0] != known.Alias {
		t.Fatalf("existing grants changed or managed alias leaked: %v", visible)
	}
	_, err = auth.Authorize(ctx, ports.AuthorityRequest{Caller: tenant, Operation: ports.OpSubmit, Node: &node.Node, Repo: &got.Alias})
	requireCode(t, err, ports.ErrNotFound)
}
