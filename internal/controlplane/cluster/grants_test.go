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

func TestSuccessorExecutionGrant(t *testing.T) {
	ctx := t.Context()
	parent := ports.TaskID("task-00000000000000000000000000000001")
	member := ports.TaskID("task-00000000000000000000000000000002")
	public := ports.TaskID("task-00000000000000000000000000000003")
	local := ports.TaskID("task-00000000000000000000000000000004")
	node := ports.NodeBinding{Cluster: "fixture", Node: "build", Instance: "registered"}
	repo := ports.Repository{Alias: "fixture", Key: "site-repo"}
	var gen ports.Generation
	epoch := ports.Epoch(3)
	raw := ports.TaskBinding{ID: member, Kind: ports.ChildTask, ParentID: &parent, ChildName: "build", Generation: &gen,
		ControlEpoch: &epoch, Owner: "operator", Repository: ports.Repository{Alias: repo.Alias, Key: "workflow-repo"}}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parent, Kind: ports.ParentTask, Owner: raw.Owner}, Epoch: epoch,
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{{Name: raw.ChildName, Execution: &node.Node}},
			NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: repo}},
		Children: []ports.ChildSnapshot{{Task: raw, Generation: gen}}}
	single := ports.TaskBinding{ID: public, Kind: ports.StandaloneTask, Owner: raw.Owner, Node: &node, LocalTaskID: &local, Repository: repo}
	row := ports.ClusterTask{Task: single, Placement: ports.Placement{LocalTaskID: local, Node: node, Repo: repo.Alias}, Spec: ports.FrozenSpec{Repo: repo}}
	store := clusterReviewAuthority{historyListFixture: historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{parent: p}, tasks: []ports.ClusterTask{row}},
		node: ports.NodeObservation{Binding: node}, members: map[ports.TaskID]ports.TaskBinding{member: raw}}
	grant := func() PrincipalGrant {
		return PrincipalGrant{Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {repo.Alias: true}},
			Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeMaintain: true}}
	}
	grants := Grants{Authority: store, Principals: map[ports.PrincipalID]PrincipalGrant{"operator": grant(), "runner": grant()}}
	operator := ports.Caller{Authority: ports.ClusterAuthority, Principal: "operator", Origin: ports.OriginCLI}
	runner := operator
	runner.Principal = "runner"
	child := raw
	child.Node, child.Repository, child.LocalTaskID = &node, repo, &member
	for _, target := range []ports.TaskBinding{child, single} {
		for _, op := range []ports.Operation{ports.OpEvidence, ports.OpResume, ports.OpSetReviewer} {
			got, err := grants.Authorize(ctx, ports.AuthorityRequest{Caller: operator, Operation: op,
				Task: &ports.TaskTarget{TaskID: target.ID}, Execution: &target})
			if err != nil || got.Task == nil || got.Task.Repository != repo || !ports.Equal(got.Task.Node, target.Node) ||
				!ports.Equal(got.Task.LocalTaskID, target.LocalTaskID) || !ports.Equal(got.Task.Generation, target.Generation) {
				t.Fatalf("%s placement: %+v, %v", op, got, err)
			}
		}
		req := ports.AuthorityRequest{Caller: runner, Operation: ports.OpSubmit, Node: &node.Node, Repo: &repo.Alias, Execution: &target}
		got, err := grants.Authorize(ctx, req)
		if err != nil || got.Task != nil || !ports.Equal(got.Repo, &repo) || !ports.Equal(got.Node, &node) {
			t.Fatalf("runner placement: %+v, %v", got, err)
		}
		moved := target
		wrong := node
		wrong.Instance = "replacement"
		moved.Node = &wrong
		req.Execution = &moved
		if _, err := grants.Authorize(ctx, req); err == nil {
			t.Fatal("placement drift accepted")
		}
		moved = target
		moved.LocalTaskID = &public
		if _, err := grants.Authorize(ctx, req); err == nil {
			t.Fatal("public ID substituted for the execution row")
		}
		if target.Kind == ports.ChildTask {
			other := gen + 1
			moved = target
			moved.Generation = &other
			if _, err := grants.Authorize(ctx, req); err == nil {
				t.Fatal("grant from an earlier generation reused")
			}
		}
		req.Execution = &target
		grants.Principals["runner"].Repositories[node.Node][repo.Alias] = false
		if _, err := grants.Authorize(ctx, req); err == nil {
			t.Fatal("revoked runner grant accepted")
		}
		grants.Principals["runner"] = grant()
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
