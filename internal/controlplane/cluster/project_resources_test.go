package cluster

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type projectCaptureInventory struct {
	ServiceAuthority
	binding ports.NodeBinding
	nodes   []ports.NodeObservation
}

func (i projectCaptureInventory) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	if i.nodes != nil {
		return i.nodes, nil
	}
	return []ports.NodeObservation{{Binding: i.binding, Ready: true, Current: true}}, nil
}

type projectCaptureFixture struct {
	ports.LocalProjectResourceNode
	captures int
}

func (*projectCaptureFixture) Declaration(ports.NodeID, ports.RepoAlias, string) (ports.SHA256, error) {
	return "", nil
}

func (n *projectCaptureFixture) Capture(context.Context, ports.Repository, []string) (ports.ResourceSnapshot, error) {
	n.captures++
	return ports.ResourceSnapshot{Base: "0123456789012345678901234567890123456789"}, nil
}

type projectCaptureTransport struct{ http.Handler }

func (t projectCaptureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	w := httptest.NewRecorder()
	t.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestProjectCaptureRPCChecksPlacementAndRepository(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "demo", Key: "/fixture/repo/.git", Root: "/fixture/repo"}
	resolved := repo
	node := &Node{Binding: binding, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo}}
	resource := &projectCaptureFixture{}
	handler := RPCHandler{Node: node, ProjectNode: resource, ControllerToken: "synthetic-token",
		AllowedHosts: map[string]bool{"node.invalid": true},
		ResolveRepository: func(context.Context, string) (ports.Repository, error) {
			return resolved, nil
		}}
	caller := ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginREST}
	grant := PrincipalGrant{Scopes: map[ports.Scope]bool{ports.ScopeControl: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{binding.Node: {repo.Alias: true}}}
	a := ProjectResources{
		Service: Service{Authority: projectCaptureInventory{binding: binding},
			Auth: Grants{Principals: map[ports.PrincipalID]PrincipalGrant{caller.Principal: grant}}},
		RPC: RPCClient{Cluster: binding.Cluster, HTTP: &http.Client{Transport: projectCaptureTransport{handler}},
			Endpoints: map[ports.NodeID]NodeEndpoint{binding.Node: {URL: "https://node.invalid", Token: "synthetic-token"}}},
	}
	q := ports.CaptureProjectResource{Repository: repo.Alias, Nodes: []ports.NodeID{binding.Node}, Paths: []string{"docs"}}

	stale := binding
	stale.Instance = "retired"
	a.Authority = projectCaptureInventory{binding: stale}
	if _, _, _, err := a.CapturePlacement(t.Context(), caller, q); errorCode(err) != ports.ErrNodeIdentityMismatch {
		t.Fatalf("stale instance returned %v", err)
	}
	a.Authority = projectCaptureInventory{binding: binding}
	resolved.Key = "/fixture/other/.git"
	if _, _, _, err := a.CapturePlacement(t.Context(), caller, q); errorCode(err) != ports.ErrBindingChanged {
		t.Fatalf("repository drift returned %v", err)
	}
	if resource.captures != 0 {
		t.Fatalf("unbound requests captured %d snapshots", resource.captures)
	}
	resolved = repo
	got, _, snapshot, err := a.CapturePlacement(t.Context(), caller, q)
	if err != nil || got != repo || !contract.ValidOID(snapshot.Base) || resource.captures != 1 {
		t.Fatalf("bound capture returned %+v, %+v, %v, count %d", got, snapshot, err, resource.captures)
	}
}

func TestProjectResourceNodesRequireAuthorizedRPCPlacement(t *testing.T) {
	const repo = ports.RepoAlias("demo")
	node := func(cluster ports.ClusterID, id ports.NodeID) ports.NodeObservation {
		return ports.NodeObservation{Binding: ports.NodeBinding{Cluster: cluster, Node: id, Instance: "fixture"},
			Ready: true, Current: true, Repositories: []ports.RepoAlias{repo}}
	}
	ready, denied, unconfigured, foreign := node("fixture", "ready"), node("fixture", "denied"),
		node("fixture", "unconfigured"), node("other", "foreign")
	stale := node("fixture", "stale")
	stale.Current = false
	inventory := projectCaptureInventory{nodes: []ports.NodeObservation{ready, denied, unconfigured, foreign, stale, ready}}
	a := ProjectResources{
		Service: Service{Authority: inventory, Auth: Grants{Principals: map[ports.PrincipalID]PrincipalGrant{
			"reader": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{
				"ready": {repo: true}, "unconfigured": {repo: true}, "foreign": {repo: true}, "stale": {repo: true},
			}},
		}}},
		RPC: RPCClient{Cluster: "fixture", Endpoints: map[ports.NodeID]NodeEndpoint{"ready": {}, "denied": {}, "foreign": {}, "stale": {}}},
	}
	caller := ports.Caller{Principal: "reader", Authority: ports.ClusterAuthority, Origin: ports.OriginREST}
	got, err := a.ResourceNodes(t.Context(), caller, repo)
	if err != nil || !slices.Equal(got, []ports.NodeID{"ready"}) {
		t.Fatalf("unexpected authorized resource nodes: %v, %v", got, err)
	}
}
