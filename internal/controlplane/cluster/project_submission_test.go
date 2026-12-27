package cluster

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestProjectCoreClusterPreflightRejectsProtectedSpec(t *testing.T) {
	caller := ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginREST}
	service := Service{
		Auth: Grants{Principals: map[ports.PrincipalID]PrincipalGrant{
			caller.Principal: {Scopes: map[ports.Scope]bool{ports.ScopeControl: true}},
		}},
		ProtectedValues: []string{"synthetic-protected-value"},
	}
	node := ports.NodeID("fixture-node")
	q := ports.SpecSource{RepoAlias: "fixture", Node: &node, RawSpec: ports.JSONDocument(`{"objective":"synthetic-protected-value"}`)}
	// There is no node backend. A protected document must be rejected before
	// normalization can validate it at a node or the outbox marks it sent.
	_, err := service.PrepareProjectSubmission(t.Context(), caller, q)
	if errorCode(err) != ports.ErrInvalidSpec {
		t.Fatalf("cluster project preflight returned %v", err)
	}
	_, err = service.Submit(t.Context(), caller, ports.SubmitRequest{SpecSource: q})
	if errorCode(err) != ports.ErrInvalidSpec {
		t.Fatalf("native cluster submission returned %v", err)
	}
}
