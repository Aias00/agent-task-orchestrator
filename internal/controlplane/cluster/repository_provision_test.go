package cluster

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestRepositoryProvisionAuthorizationAndNodeFence(t *testing.T) {
	node := ports.NodeID("node")
	c := ports.Caller{Principal: "operator", Origin: ports.OriginMCP, Authority: ports.ClusterAuthority}
	r := ports.AuthorityRequest{Caller: c, Operation: ports.OpRepositoryProvision, Node: &node}
	a := Grants{Principals: map[ports.PrincipalID]PrincipalGrant{
		"operator": {Scopes: map[ports.Scope]bool{ports.ScopeMaintain: true}, ManagedNodes: map[ports.NodeID]bool{node: true}},
		"tenant":   {Scopes: map[ports.Scope]bool{ports.ScopeMaintain: true}},
		"reader":   {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, ManagedNodes: map[ports.NodeID]bool{node: true}},
	}}
	if _, err := a.Authorize(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for _, id := range []ports.PrincipalID{"tenant", "reader"} {
		r.Caller.Principal = id
		if _, err := a.Authorize(t.Context(), r); errorCode(err) != ports.ErrForbidden {
			t.Fatalf("principal %q provision decision: %v", id, err)
		}
	}
	r.Caller = c
	if _, err := (Service{Auth: a}).ProvisionRepository(t.Context(), c, ports.RepositoryProvision{
		Node: node, Key: "fixture", Remote: "https://example.invalid/ghp_synthetictestvalue/repo.git",
	}); errorCode(err) != ports.ErrInvalidRepo {
		t.Fatalf("credential-shaped URL path returned %v", err)
	}
	ungranted := ports.NodeID("other")
	r.Node = &ungranted
	if _, err := a.Authorize(t.Context(), r); errorCode(err) != ports.ErrForbidden {
		t.Fatalf("ungranted node provision decision: %v", err)
	}
	site := &Node{Binding: ports.NodeBinding{Cluster: "cluster", Node: node, Instance: "running"}}
	stale := site.Binding
	stale.Instance = "stale"
	if _, err := site.ProvisionRepository(t.Context(), stale, ports.ManagedRepository{}); errorCode(err) != ports.ErrNodeIdentityMismatch {
		t.Fatalf("stale node identity: %v", err)
	}
	if _, err := site.ProvisionRepository(t.Context(), site.Binding, ports.ManagedRepository{}); errorCode(err) != ports.ErrUnsupportedCapability {
		t.Fatalf("unconfigured node managed mode: %v", err)
	}
}
