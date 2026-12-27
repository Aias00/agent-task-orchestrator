package cluster

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestClusterReadOnlyScopes(t *testing.T) {
	grants := Grants{Principals: map[ports.PrincipalID]PrincipalGrant{
		"reader": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}},
	}}
	request := ports.AuthorityRequest{Caller: ports.Caller{Principal: "reader", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}, Operation: ports.OpList}
	if _, err := grants.Authorize(t.Context(), request); err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, op := range []ports.Operation{ports.OpSubmit, ports.OpRuntimeStatus, ports.OpRuntimeDrain} {
		request.Operation = op
		if _, err := grants.Authorize(t.Context(), request); errorCode(err) != ports.ErrForbidden {
			t.Errorf("%s: got %v, want forbidden", op, err)
		}
	}
}

func TestClusterHumanAccessToAnotherOwnersTasks(t *testing.T) {
	parentID := ports.TaskID("task-00000000000000000000000000000001")
	childID := ports.TaskID("task-00000000000000000000000000000002")
	parent := ports.ParentSnapshot{
		Task:       ports.TaskBinding{ID: parentID, Kind: ports.ParentTask, Owner: "owner"},
		Definition: ports.ParentDefinition{NodeRepositories: map[ports.NodeID]ports.Repository{"node": {Alias: "demo"}}},
	}
	authority := clusterReviewAuthority{
		historyListFixture: historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{parentID: parent}},
		members:            map[ports.TaskID]ports.TaskBinding{childID: {ID: childID, Kind: ports.ChildTask, ParentID: &parentID}},
	}
	grant := PrincipalGrant{
		Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true, ports.ScopeMaintain: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"node": {"demo": true}},
	}
	grants := Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{"owner": grant, "reviewer": grant}}
	for _, id := range []ports.TaskID{parentID, childID} {
		request := ports.AuthorityRequest{Caller: ports.Caller{Principal: "reviewer", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}, Task: &ports.TaskTarget{TaskID: id}}
		for _, op := range []ports.Operation{ports.OpStatus, ports.OpAnswer} {
			request.Operation = op
			if scope, err := grants.Authorize(t.Context(), request); err != nil || scope.Task == nil || scope.Task.ID != id {
				t.Errorf("reviewer %s on %s: got %+v, %v", op, id, scope.Task, err)
			}
		}
		for _, op := range []ports.Operation{ports.OpCleanup, ports.OpRecheck, ports.OpSetReviewer} {
			request.Operation = op
			request.Caller.Principal = "reviewer"
			if _, err := grants.Authorize(t.Context(), request); errorCode(err) != ports.ErrNotFound {
				t.Errorf("reviewer %s on %s: got %v, want not found", op, id, err)
			}
			request.Caller.Principal = "owner"
			if _, err := grants.Authorize(t.Context(), request); err != nil {
				t.Errorf("owner %s on %s: %v", op, id, err)
			}
		}
	}
}
