package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

type boardTestAuthority struct {
	ServiceAuthority // Every legacy per-task query panics if invoked.
	view             ports.ClusterBoardAuthorityView
	scope            ports.ClusterBoardReadScope
	reads            int
}

func (a *boardTestAuthority) ClusterBoardAuthority(_ context.Context, scope ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error) {
	a.scope = scope
	a.reads++
	return a.view, nil
}

type boardNoNodeRPC struct{ ports.NodeRPC }

func boardTestID(kind string, id int) string { return fmt.Sprintf("%s-%032x", kind, id) }

func boardTestService(a *boardTestAuthority, nodes ...ports.NodeID) (Service, ports.Caller) {
	grant := PrincipalGrant{
		Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true},
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{},
	}
	for _, node := range nodes {
		grant.Repositories[node] = map[ports.RepoAlias]bool{"demo": true}
	}
	c := ports.Caller{Principal: "alice", Origin: ports.OriginREST, Authority: ports.ClusterAuthority}
	reader := Service{Authority: a, Auth: Grants{Authority: a, Principals: map[ports.PrincipalID]PrincipalGrant{c.Principal: grant}},
		NodesRPC: boardNoNodeRPC{}, RPCTimeout: time.Second}
	return reader, c
}

func boardTestTask(number int, node ports.NodeBinding, state ports.TaskState) ports.ClusterTask {
	id := ports.TaskID(boardTestID("task", number))
	local := ports.TaskID(boardTestID("task", 100+number))
	run := ports.RunID(boardTestID("run", number))
	return ports.ClusterTask{Task: ports.TaskBinding{ID: id, Kind: ports.StandaloneTask},
		Placement: ports.Placement{Node: node, Repo: "demo", LocalTaskID: local},
		Status:    state, Desired: "run", Snapshot: &ports.StatusView{
			Document: json.RawMessage(fmt.Sprintf(`{"status":%q,"execution":{"run_id":%q}}`, state, run)),
		},
	}
}

func boardTestSample(row ports.ClusterTask, at time.Time, occurrence bool) ports.ClusterBoardObservation {
	run := ports.RunID(boardTestID("run", 1))
	if row.Task.ID != ports.TaskID(boardTestID("task", 1)) {
		var cp standaloneActionCheckpoint
		_ = json.Unmarshal(row.Snapshot.Document, &cp)
		run = *cp.Execution.RunID
	}
	request := ports.RequestID(boardTestID("request", 1))
	q := ports.BoardQuestion{ID: request}
	if occurrence {
		o := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: row.Placement.LocalTaskID, QuestionID: request, RunID: &run})
		q.Occurrence = &o
	}
	return ports.ClusterBoardObservation{Node: row.Placement.Node, ObservedAt: at,
		BoardObservation: ports.BoardObservation{ExecutionBinding: ports.ExecutionBinding{TaskID: row.Placement.LocalTaskID, RunID: &run},
			Cursor: 5, Revision: 1, ExecutionCount: 2, Questions: []ports.BoardQuestion{q, q}},
	}
}

func TestExecutionBoardInsightsClusterPaginationAndAuthorization(t *testing.T) {
	now := time.Now().UTC()
	hub := ports.NodeBinding{Cluster: "fixture", Node: "hub", Instance: "instance-hub"}
	offline := ports.NodeBinding{Cluster: "fixture", Node: "offline", Instance: "instance-offline"}
	secret := ports.NodeBinding{Cluster: "fixture", Node: "hidden", Instance: "private"}
	first := boardTestTask(1, hub, "waiting_input")
	stale := boardTestTask(2, hub, "waiting_input")
	legacy := boardTestTask(3, hub, "waiting_input")
	down := boardTestTask(4, offline, "waiting_input")
	hidden := boardTestTask(5, secret, "waiting_input")
	project := ports.ProjectID("project-fixture")
	a := &boardTestAuthority{view: ports.ClusterBoardAuthorityView{Sequence: 17, Now: now,
		Tasks:    []ports.ClusterTask{hidden, down, stale, legacy, first},
		Projects: map[ports.TaskID]ports.ProjectID{first.Task.ID: project},
		Nodes: map[ports.NodeID]ports.NodeObservation{
			hub.Node: {Binding: hub, Current: true, Ready: true}, offline.Node: {Binding: offline},
			secret.Node: {Binding: secret, Current: true, Ready: true},
		},
		Observations: map[ports.TaskID]ports.ClusterBoardObservation{
			first.Task.ID: boardTestSample(first, now, true), hidden.Task.ID: boardTestSample(hidden, now, true),
			stale.Task.ID:  boardTestSample(stale, now.Add(-91*time.Second), true),
			legacy.Task.ID: boardTestSample(legacy, now, false), down.Task.ID: boardTestSample(down, now, true),
		},
	}}
	reader, c := boardTestService(a, hub.Node, offline.Node)
	ctx := t.Context()
	page, err := reader.ReadExecutionBoard(ctx, c, ports.ExecutionBoardQuery{Limit: 1})
	if err != nil || page.Sequence != 17 || page.AssignedCount != 1 || len(page.Groups) != 1 ||
		page.NextCursor == nil || page.Groups[0].Root.TaskID != first.Task.ID || a.reads != 1 || a.scope.Principal != c.Principal {
		t.Fatalf("unexpected authorized first page: %+v, %v", page, err)
	}
	wantInbox := []ports.ExecutionInsightsBucket{{DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleHuman, Count: 1}}
	if page.Insights == nil || !slices.Equal(page.Insights.Inbox, wantInbox) ||
		boardInsightsTotal(page.Insights.Matching) != 4 || boardInsightsTotal(page.Insights.Standalone) != 3 {
		t.Fatalf("wrong authorized insights: %+v", page.Insights)
	}
	card := presentation.ProjectExecutionBoard(page).Groups[0].Root
	if card.DisplayPhase != ports.PhaseNeedsInput || !card.AssignedToMe || len(card.Questions) != 1 || card.Questions[0].OccurrenceID == "" {
		t.Fatalf("wrong live question projection: %+v", card)
	}
	for id, code := range map[ports.TaskID]string{stale.Task.ID: "checkpoint_stale", down.Task.ID: "source_unavailable", legacy.Task.ID: "question_occurrence_unavailable"} {
		if !slices.ContainsFunc(page.MissingSources, func(g ports.ActionItemGap) bool {
			return g.TaskID == id && g.Code == code && g.ObservedAt != nil
		}) {
			t.Fatalf("missing source coverage %s for %s: %+v", code, id, page.MissingSources)
		}
	}
	if slices.Contains(page.Filters.Nodes, secret.Node) {
		t.Fatalf("hidden node leaked through options: %+v", page.Filters)
	}
	next, err := reader.ReadExecutionBoard(ctx, c, ports.ExecutionBoardQuery{Cursor: *page.NextCursor, Limit: 1})
	if err != nil || len(next.Groups) != 1 || next.Groups[0].Root.TaskID != stale.Task.ID || next.AssignedCount != 1 {
		t.Fatalf("wrong continuation: %+v, %v", next, err)
	}
	if !reflect.DeepEqual(page.Insights, next.Insights) {
		t.Fatalf("root cursor changed insights: %+v vs %+v", page.Insights, next.Insights)
	}
	mine, err := reader.ReadExecutionBoard(ctx, c, ports.ExecutionBoardQuery{AssignedToMe: true, ProjectID: &project, Sort: ports.BoardUpdatedNewest})
	if err != nil || len(mine.Groups) != 1 || mine.Groups[0].Root.TaskID != first.Task.ID {
		t.Fatalf("wrong project question view: %+v, %v", mine, err)
	}
	if !slices.Equal(mine.Insights.Matching, wantInbox) || len(mine.Insights.Standalone) != 0 || !slices.Equal(mine.Insights.Inbox, wantInbox) {
		t.Fatalf("project or assignment filter ignored: %+v", mine.Insights)
	}
	grants := reader.Auth.(Grants)
	delete(grants.Principals[c.Principal].Scopes, ports.ScopeHuman)
	revoked, err := reader.ReadExecutionBoard(ctx, c, ports.ExecutionBoardQuery{})
	if err != nil || revoked.AssignedCount != 0 || len(revoked.Groups) != 4 ||
		presentation.ProjectExecutionBoard(revoked).Groups[0].Root.AssignedToMe {
		t.Fatalf("human permission leaked after revocation: %+v, %v", revoked, err)
	}
	if len(revoked.Insights.Inbox) != 0 {
		t.Fatalf("human permission leaked in insights: %+v", revoked.Insights)
	}
	if _, err := reader.ReadExecutionBoard(ctx, c, ports.ExecutionBoardQuery{Cursor: *page.NextCursor}); errorCode(err) != ports.ErrStaleRequest {
		t.Fatalf("cursor survived grant change: %v", err)
	}
}

func TestExecutionBoardOrderingClusterRootAndMemberPages(t *testing.T) {
	ctx := t.Context()
	node := ports.NodeBinding{Cluster: "fixture", Node: "hub", Instance: "instance-hub"}
	other := ports.NodeBinding{Cluster: "fixture", Node: "private", Instance: "instance-private"}
	a := &boardTestAuthority{}
	reader, caller := boardTestService(a, node.Node)
	sec := func(n int64) *time.Time { return new(time.Unix(n, 0).UTC()) }
	ones := boardTestTask(1, node, "queued")
	ones.Lifecycle = ports.TaskLifecycleTimes{CreatedAt: sec(100), UpdatedAt: sec(300)}
	two := boardTestTask(2, node, "queued")
	two.Lifecycle = ports.TaskLifecycleTimes{CreatedAt: sec(100), UpdatedAt: sec(100)}
	legacy := boardTestTask(3, node, "queued")
	legacy.ObservedAt = sec(1000)
	hidden := boardTestTask(4, other, "queued")
	hidden.Lifecycle = ports.TaskLifecycleTimes{CreatedAt: sec(2000), UpdatedAt: sec(2000)}
	project := ports.ProjectID(boardTestID("project", 1))
	p := ports.ParentSnapshot{
		Task:      ports.TaskBinding{ID: ports.TaskID(boardTestID("task", 10)), Owner: caller.Principal, Kind: ports.ParentTask},
		CreatedAt: sec(200), Updated: *sec(200), Status: "queued",
		TaskTimes: map[ports.TaskID]ports.TaskLifecycleTimes{},
		Definition: ports.ParentDefinition{FinalExecution: &node.Node,
			NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: {Alias: "demo"}}},
	}
	for i, name := range []string{"first", "second", "legacy", "__final__"} {
		kind := ports.ChildTask
		if name == "__final__" {
			kind = ports.FinalTask
		}
		ch := ports.ChildSnapshot{Task: ports.TaskBinding{
			ID: ports.TaskID(boardTestID("task", i+11)), Kind: kind, ChildName: name}, State: "pending"}
		if kind == ports.FinalTask {
			p.Final = ch
		} else {
			p.Children = append(p.Children, ch)
			p.Definition.Children = append(p.Definition.Children, ports.ChildDefinition{Name: name, Execution: &node.Node})
		}
	}
	first, second, unknown := p.Children[0].Task.ID, p.Children[1].Task.ID, p.Children[2].Task.ID
	p.TaskTimes[first] = ports.TaskLifecycleTimes{CreatedAt: sec(250), UpdatedAt: sec(260)}
	p.TaskTimes[second] = ports.TaskLifecycleTimes{CreatedAt: sec(90), UpdatedAt: sec(270)}
	p.TaskTimes[p.Final.Task.ID] = ports.TaskLifecycleTimes{CreatedAt: sec(200), UpdatedAt: sec(400)}
	a.view = ports.ClusterBoardAuthorityView{Tasks: []ports.ClusterTask{hidden, legacy, two, ones}, Parents: []ports.ParentSnapshot{p},
		Projects: map[ports.TaskID]ports.ProjectID{p.Task.ID: project}}
	read := func(q ports.ExecutionBoardQuery) ports.ExecutionBoardSnapshot {
		t.Helper()
		out, err := reader.ReadExecutionBoard(ctx, caller, q)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tc := range []struct {
		sort    ports.ExecutionBoardSort
		roots   []ports.TaskID
		members []ports.TaskID
	}{
		{ports.BoardCreatedNewest, []ports.TaskID{p.Task.ID, ones.Task.ID, two.Task.ID, legacy.Task.ID}, []ports.TaskID{first, second, unknown}},
		{ports.BoardCreatedOldest, []ports.TaskID{ones.Task.ID, two.Task.ID, p.Task.ID, legacy.Task.ID}, []ports.TaskID{second, first, unknown}},
		{ports.BoardUpdatedNewest, []ports.TaskID{ones.Task.ID, p.Task.ID, two.Task.ID, legacy.Task.ID}, []ports.TaskID{second, first, unknown}},
		{ports.BoardUpdatedOldest, []ports.TaskID{two.Task.ID, p.Task.ID, ones.Task.ID, legacy.Task.ID}, []ports.TaskID{first, second, unknown}},
	} {
		t.Run(string(tc.sort), func(t *testing.T) {
			query := ports.ExecutionBoardQuery{Sort: tc.sort, Limit: 1}
			for i, id := range tc.roots {
				page := read(query)
				if len(page.Groups) != 1 || page.Groups[0].Root.TaskID != id || (page.NextCursor != nil) != (i < len(tc.roots)-1) {
					t.Fatalf("root page %d wanted %s: %+v", i, id, page)
				}
				if page.NextCursor != nil {
					query.Cursor = *page.NextCursor
				}
			}
			query = ports.ExecutionBoardQuery{Sort: tc.sort, Limit: 1, MemberLimit: 1, ProjectID: &project}
			for i, id := range tc.members {
				group := read(query).Groups[0]
				if group.Root.TaskID != p.Task.ID || len(group.Members) != 1 || group.Members[0].TaskID != id ||
					(group.NextMemberCursor != nil) != (i < len(tc.members)-1) || group.FinalAcceptance == nil ||
					!record.Equal(group.FinalAcceptance.UpdatedAt, p.TaskTimes[p.Final.Task.ID].UpdatedAt) {
					t.Fatalf("member page %d wanted %s: %+v", i, id, group)
				}
				if group.NextMemberCursor != nil {
					query.MemberCursor, query.RootTaskID = *group.NextMemberCursor, &p.Task.ID
				}
			}
		})
	}
	q := ports.ExecutionBoardQuery{Sort: ports.BoardUpdatedNewest, MemberLimit: 1, ProjectID: &project}
	q.MemberCursor, q.RootTaskID = *read(q).Groups[0].NextMemberCursor, &p.Task.ID
	changed := q
	changed.Sort = ports.BoardUpdatedOldest
	if _, err := reader.ReadExecutionBoard(ctx, caller, changed); errorCode(err) != ports.ErrStaleRequest {
		t.Fatalf("cross-sort member cursor returned %v", err)
	}
	changed = q
	changed.ProjectID = nil
	if _, err := reader.ReadExecutionBoard(ctx, caller, changed); errorCode(err) != ports.ErrStaleRequest {
		t.Fatalf("cross-project member cursor returned %v", err)
	}
	p.TaskTimes[first] = ports.TaskLifecycleTimes{UpdatedAt: sec(500)}
	if _, err := reader.ReadExecutionBoard(ctx, caller, q); errorCode(err) != ports.ErrStaleRequest {
		t.Fatalf("stale member order returned %v", err)
	}
}

func TestExecutionBoardInsightsClusterMembersAndParents(t *testing.T) {
	now := time.Now().UTC()
	node := ports.NodeBinding{Cluster: "fixture", Node: "hub", Instance: "instance-hub"}
	a := &boardTestAuthority{view: ports.ClusterBoardAuthorityView{Now: now, Sequence: 3, Nodes: map[ports.NodeID]ports.NodeObservation{
		node.Node: {Binding: node, Current: true, Ready: true},
	}, Observations: map[ports.TaskID]ports.ClusterBoardObservation{}}}
	reader, c := boardTestService(a, node.Node)
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(boardTestID("task", 10)), Owner: c.Principal, Kind: ports.ParentTask},
		Status: "running", Definition: ports.ParentDefinition{MaxParallel: 2, FinalExecution: &node.Node,
			NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: {Alias: "demo"}},
			Children:         []ports.ChildDefinition{{Name: "compile", Execution: &node.Node}, {Name: "test", DependsOn: []string{"compile"}, Execution: &node.Node}}},
	}
	run := ports.RunID(boardTestID("run", 1))
	current := ports.Generation(2)
	old := ports.Generation(1)
	member := ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(boardTestID("task", 11)),
		Kind: ports.ChildTask, ChildName: "compile", Generation: &current}, State: "waiting_input", Generation: current, RunID: &run}
	waiting := ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(boardTestID("task", 12)),
		Kind: ports.ChildTask, ChildName: "test", Generation: &current}, State: "pending", Generation: current}
	p.Children = []ports.ChildSnapshot{member, waiting}
	p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(boardTestID("task", 13)), Kind: ports.FinalTask, ChildName: "__final__"}, State: "pending"}
	a.view.Parents = []ports.ParentSnapshot{p}
	q := ports.RequestID(boardTestID("request", 1))
	occurrence := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: member.Task.ID, RunID: &run, QuestionID: q, Generation: &old})
	sample := ports.ClusterBoardObservation{Node: node, ObservedAt: now, BoardObservation: ports.BoardObservation{
		ExecutionBinding: ports.ExecutionBinding{TaskID: member.Task.ID, RunID: &run, Generation: &old},
		Cursor:           9, Revision: 1, ExecutionCount: 2, Questions: []ports.BoardQuestion{{ID: q, Occurrence: &occurrence}},
		RunActive: true, ActiveWorker: new(true), ActiveWorkerAt: &now, Activity: "quiet", DiffUnavailableAt: &now,
	}}
	a.view.Observations[member.Task.ID] = sample
	page, err := reader.ReadExecutionBoard(t.Context(), c, ports.ExecutionBoardQuery{MemberLimit: 1})
	if err != nil || page.AssignedCount != 0 || len(page.Groups) != 1 || page.Groups[0].Summary.ChildCount != 2 ||
		page.Groups[0].NextMemberCursor == nil || page.Groups[0].FinalAcceptance == nil {
		t.Fatalf("old generation affected current board: %+v %v", page, err)
	}
	if page.Insights == nil || boardInsightsTotal(page.Insights.Matching) != 4 || len(page.Insights.Inbox) != 0 {
		t.Fatalf("wrong parent aggregate: %+v", page.Insights)
	}
	hasDiffGap := func(f ports.ExecutionPhaseFacts) bool {
		return slices.ContainsFunc(f.MissingSources, func(g ports.ActionItemGap) bool { return g.Code == "diff_unavailable" })
	}
	if got := page.Groups[0].Members[0]; got.Activity != "" || got.ActiveWorker != nil || hasDiffGap(got) {
		t.Fatalf("old generation observations leaked: %+v", got)
	}
	next, err := reader.ReadExecutionBoard(t.Context(), c, ports.ExecutionBoardQuery{RootTaskID: &p.Task.ID, MemberCursor: *page.Groups[0].NextMemberCursor})
	if err != nil || len(next.Groups) != 1 || len(next.Groups[0].Members) != 1 || next.Groups[0].Members[0].TaskID != waiting.Task.ID ||
		len(next.Groups[0].Members[0].WaitingFor) != 1 || next.Groups[0].Summary.ChildCount != 2 {
		t.Fatalf("member continuation lost authorized totals/dependency: %+v %v", next, err)
	}
	if !reflect.DeepEqual(page.Insights, next.Insights) {
		t.Fatalf("member cursor changed insights: %+v vs %+v", page.Insights, next.Insights)
	}
	sample.Generation = &current
	occurrence.Generation = &current
	occurrence = task.BindDecision(occurrence)
	a.view.Observations[member.Task.ID] = sample
	updated, err := reader.ReadExecutionBoard(t.Context(), c, ports.ExecutionBoardQuery{AssignedToMe: true})
	if err != nil || updated.AssignedCount != 1 || len(updated.Groups) != 1 || updated.Groups[0].Summary.MatchedCount != 1 {
		t.Fatalf("current member question missing: %+v %v", updated, err)
	}
	if updated.Groups[0].RootMatched || len(updated.Insights.Matching) != 1 ||
		updated.Insights.Matching[0] != (ports.ExecutionInsightsBucket{DisplayPhase: ports.PhaseNeedsInput, Responsible: ports.ResponsibleHuman, Count: 1}) ||
		!slices.Equal(updated.Insights.Matching, updated.Insights.Inbox) {
		t.Fatalf("wrong member-only aggregate: %+v", updated.Insights)
	}
	if got := updated.Groups[0].Members[0]; got.Activity != "quiet" || got.ActiveWorker == nil || !*got.ActiveWorker || !hasDiffGap(got) {
		t.Fatalf("missing current activity or diff gap: %+v", got)
	}
	stale := now.Add(-2 * ports.WorkerActivityTTL)
	sample.ActiveWorkerAt, sample.DiffUnavailableAt = &stale, &stale
	a.view.Observations[member.Task.ID] = sample
	updated, err = reader.ReadExecutionBoard(t.Context(), c, ports.ExecutionBoardQuery{AssignedToMe: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := updated.Groups[0].Members[0]; got.Activity != "" || got.ActiveWorker != nil || hasDiffGap(got) {
		t.Fatalf("stale worker evidence survived a fresh heartbeat: %+v", got)
	}
	a.view.Projects = map[ports.TaskID]ports.ProjectID{p.Task.ID: ""} // Linked, but project access is denied.
	hidden, err := reader.ReadExecutionBoard(t.Context(), c, ports.ExecutionBoardQuery{})
	if err != nil || len(hidden.Groups) != 0 || len(hidden.Insights.Matching) != 0 {
		t.Fatalf("unauthorized root or members counted: %+v, %v", hidden, err)
	}
}

func boardInsightsTotal(buckets []ports.ExecutionInsightsBucket) (total int) {
	for _, bucket := range buckets {
		total += bucket.Count
	}
	return total
}
