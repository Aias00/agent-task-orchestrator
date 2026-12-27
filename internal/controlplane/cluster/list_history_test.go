package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type historyListFixture struct {
	ServiceAuthority
	ids     []ports.TaskID
	parents map[ports.TaskID]ports.ParentSnapshot
	tasks   []ports.ClusterTask
}

func (f historyListFixture) ParentIDs(_ context.Context, cursor *ports.TaskID, limit int) ([]ports.TaskID, error) {
	var ids []ports.TaskID
	for _, id := range f.ids {
		if cursor == nil || id > *cursor {
			ids = append(ids, id)
			if len(ids) == limit {
				break
			}
		}
	}
	return ids, nil
}

func (f historyListFixture) Parent(_ context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	if p, ok := f.parents[id]; ok {
		return p, nil
	}
	return ports.ParentSnapshot{}, record.Error(ports.ErrNotFound)
}

func (f historyListFixture) ResolveMember(context.Context, ports.TaskID) (*ports.TaskBinding, error) {
	return nil, nil
}

func (f historyListFixture) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	for _, t := range f.tasks {
		if t.Task.ID == id {
			return t, nil
		}
	}
	return ports.ClusterTask{}, record.Error(ports.ErrNotFound)
}

func (f historyListFixture) ClusterTasks(_ context.Context, q ports.ListRequest) ([]ports.ClusterTask, error) {
	var tasks []ports.ClusterTask
	for _, t := range f.tasks {
		if (q.Cursor == nil || t.Task.ID > *q.Cursor) && (q.Repo == nil || t.Placement.Repo == *q.Repo) && (q.Node == nil || t.Placement.Node.Node == *q.Node) {
			tasks = append(tasks, t)
		}
	}
	return tasks[:min(len(tasks), *q.Limit)], nil
}

func TestListUsesMemberIDsAndCurrentGrantsAcrossHistoricalPages(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	ctx := t.Context()
	id := func(n int) ports.TaskID { return ports.TaskID(fmt.Sprintf("task-%032x", n)) }
	alpha, beta := ports.Repository{Alias: "alpha"}, ports.Repository{Alias: "beta"}
	node1, node2 := ports.NodeID("node1"), ports.NodeID("node2")
	f := historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{}}
	for i := range 101 {
		parent := id(300 + i)
		f.ids = append(f.ids, parent)
		f.parents[parent] = ports.ParentSnapshot{Task: ports.TaskBinding{ID: parent, Owner: "hidden", Kind: ports.ParentTask},
			Definition: ports.ParentDefinition{NodeRepositories: map[ports.NodeID]ports.Repository{node1: {Alias: "hidden"}}}}
	}
	addParent := func(parent, child, final ports.TaskID, owner ports.PrincipalID, repo ports.Repository, finalNode *ports.NodeID, status ports.TaskState) {
		f.ids = append(f.ids, parent)
		f.parents[parent] = ports.ParentSnapshot{Status: status, Task: ports.TaskBinding{ID: parent, Owner: owner, Kind: ports.ParentTask, Repository: repo},
			Definition: ports.ParentDefinition{FinalExecution: finalNode, NodeRepositories: map[ports.NodeID]ports.Repository{node1: repo, *finalNode: repo},
				Children: []ports.ChildDefinition{{Name: "child", Execution: &node1}}},
			Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: child, ChildName: "child", Kind: ports.ChildTask, ParentID: &parent, Repository: repo}}},
			Final:    ports.ChildSnapshot{Task: ports.TaskBinding{ID: final, ChildName: "__final__", Kind: ports.FinalTask, ParentID: &parent, Repository: repo}}}
	}
	addParent(id(900), id(10), id(950), "alice", alpha, &node1, "completed")
	addParent(id(901), id(40), id(960), "bob", beta, &node2, "stopped")
	f.tasks = []ports.ClusterTask{{Task: ports.TaskBinding{ID: id(501), Kind: ports.StandaloneTask, Repository: alpha},
		Placement: ports.Placement{Repo: alpha.Alias, Node: ports.NodeBinding{Node: node1}}}}
	read, human := map[ports.Scope]bool{ports.ScopeRead: true}, map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}
	full := map[ports.NodeID]map[ports.RepoAlias]bool{node1: {alpha.Alias: true, beta.Alias: true}, node2: {beta.Alias: true}}
	partial := map[ports.NodeID]map[ports.RepoAlias]bool{node1: {alpha.Alias: true, beta.Alias: true}}
	s := Service{Authority: f, Index: f, Auth: Grants{Authority: f, Principals: map[ports.PrincipalID]PrincipalGrant{
		"alice": {Scopes: read, Repositories: full}, "bob": {Scopes: read, Repositories: full},
		"reviewer": {Scopes: human, Repositories: full}, "partial": {Scopes: human, Repositories: partial},
	}}}
	parent := id(901)
	gw := gateway.Gateway{Backend: gateway.Backend{Queries: s, Authorizer: s.Auth}}
	for _, tc := range []struct {
		node ports.NodeID
		want []ports.TaskID
	}{
		{node1, []ports.TaskID{id(10), id(40), id(501), id(900), id(950)}},
		{node2, []ports.TaskID{id(901), id(960)}},
	} {
		caller := ports.Caller{Principal: "reviewer", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}
		args := map[string]any{"node": string(tc.node), "limit": "1"}
		for i, want := range tc.want {
			reply := gw.Call(ctx, caller, ports.OpList, args)
			var page ports.TaskList
			more := i < len(tc.want)-1
			if !reply.OK || json.Unmarshal(reply.Data, &page) != nil || len(page.Tasks) != 1 || page.Tasks[0].Task.ID != want ||
				page.HasMore != more || (page.NextCursor != nil) != more {
				t.Fatalf("node %s page %d, want %s: %+v", tc.node, i, want, reply)
			}
			if more {
				if *page.NextCursor != want {
					t.Fatalf("node %s cursor = %s, want %s", tc.node, *page.NextCursor, want)
				}
				args["cursor"] = string(*page.NextCursor)
			}
		}
	}
	partialCaller := ports.Caller{Principal: "partial", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}
	if reply := gw.Call(ctx, partialCaller, ports.OpList, map[string]any{"node": string(node2)}); reply.OK || reply.Error.Code != ports.ErrNotFound {
		t.Fatalf("unauthorized node query: %+v", reply)
	}
	if reply := gw.Call(ctx, partialCaller, ports.OpList, map[string]any{"node": "bad/node"}); reply.OK || reply.Error.Code != ports.ErrUsage {
		t.Fatalf("invalid node query: %+v", reply)
	}
	for _, tc := range []struct {
		name  string
		actor ports.PrincipalID
		query ports.ListRequest
		want  []ports.TaskID
	}{
		{"owner", "alice", ports.ListRequest{}, []ports.TaskID{id(10), id(501), id(900), id(950)}},
		{"other owner", "bob", ports.ListRequest{}, []ports.TaskID{id(40), id(501), id(901), id(960)}},
		{"human", "reviewer", ports.ListRequest{}, []ports.TaskID{id(10), id(40), id(501), id(900), id(901), id(950), id(960)}},
		{"missing site grant", "partial", ports.ListRequest{Repo: &beta.Alias}, nil},
		{"repo and execution site", "reviewer", ports.ListRequest{Repo: &beta.Alias, Node: &node1}, []ports.TaskID{id(40)}},
		{"parent members", "reviewer", ports.ListRequest{ParentTaskID: &parent}, []ports.TaskID{id(40), id(960)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.query
			limit := 1
			q.Limit = &limit
			caller := ports.Caller{Principal: tc.actor, Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}
			var got []ports.TaskID
			for {
				page, err := s.List(ctx, caller, q)
				if err != nil || len(page.Tasks) > limit {
					t.Fatalf("list returned %+v, %v", page, err)
				}
				for _, row := range page.Tasks {
					got = append(got, row.Task.ID)
				}
				if !page.HasMore {
					if page.NextCursor != nil {
						t.Fatalf("terminal page has cursor %v", *page.NextCursor)
					}
					break
				}
				if len(page.Tasks) != 1 || page.NextCursor == nil || *page.NextCursor != got[len(got)-1] || (q.Cursor != nil && *page.NextCursor <= *q.Cursor) {
					t.Fatalf("cursor failed to advance: %+v", page)
				}
				q.Cursor = page.NextCursor
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
