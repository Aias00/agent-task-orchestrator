package cluster

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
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
	memberView := boardView{authority: a.view, grant: PrincipalGrant{
		Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {"demo": true}},
	}}
	for _, state := range []string{"running", "blocked", "unknown"} {
		p.Children[0].State = state
		if got := memberView.parent(p).Members[0]; len(got.Questions) != 1 {
			t.Errorf("member in %s lost its current question: %+v", state, got)
		}
	}
	for _, state := range []ports.TaskState{"completed", "notifying", "stopped", "cancelled"} {
		p.Status = state
		if got := memberView.parent(p).Members[0]; len(got.Questions) != 0 {
			t.Errorf("member of %s workflow exposed questions: %+v", state, got)
		}
	}
	a.view.Projects = map[ports.TaskID]ports.ProjectID{p.Task.ID: ""} // Linked, but project access is denied.
	hidden, err := reader.ReadExecutionBoard(t.Context(), c, ports.ExecutionBoardQuery{})
	if err != nil || len(hidden.Groups) != 0 || len(hidden.Insights.Matching) != 0 {
		t.Fatalf("unauthorized root or members counted: %+v, %v", hidden, err)
	}
}

func TestBoardHostCheckRequiresReadyBoundNode(t *testing.T) {
	now := time.Now()
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
	run := ports.RunID(boardTestID("run", 1))
	binding := ports.ExecutionBinding{TaskID: ports.TaskID(boardTestID("task", 1)), RunID: &run}
	sample := ports.ClusterBoardObservation{Node: node, ObservedAt: now, BoardObservation: ports.BoardObservation{
		ExecutionBinding: binding, HostCheck: &ports.HostCheckGuidance{
			Open: 1, OriginRun: &run, Phase: "host_check_running", Owner: ports.ProcessCheck, Next: "Inspect the check receipt",
		},
	}}
	for _, tc := range []struct {
		name           string
		current, ready bool
		instance       ports.InstanceID
		gap            string
	}{
		{"ready", true, true, node.Instance, ""},
		{"disconnected", false, true, node.Instance, "source_unavailable"},
		{"unready", true, false, node.Instance, "source_unavailable"},
		{"rebound", true, true, "replacement", "source_binding_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actual := node
			actual.Instance = tc.instance
			v := boardView{authority: ports.ClusterBoardAuthorityView{Now: now,
				Nodes:        map[ports.NodeID]ports.NodeObservation{node.Node: {Binding: actual, Current: tc.current, Ready: tc.ready}},
				Observations: map[ports.TaskID]ports.ClusterBoardObservation{binding.TaskID: sample},
			}}
			f := ports.ExecutionPhaseFacts{Kind: ports.StandaloneTask, RawStatus: "blocked",
				ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: binding}}
			want := presentation.ProjectExecutionPhase("", f)
			v.observe(&f, node, f.TaskID, true, nil, "")
			got := presentation.ProjectExecutionPhase("", f)
			if tc.gap == "" {
				if got.HostCheck == nil || got.DisplayPhase != ports.PhaseVerifying ||
					got.Responsible != ports.ResponsibleExecutionHost || got.NextStep != sample.HostCheck.Next {
					t.Fatalf("lost ready host-check guidance: %+v", got)
				}
			} else if got.HostCheck != nil || got.DisplayPhase != want.DisplayPhase ||
				got.Responsible != want.Responsible || got.NextStep != want.NextStep ||
				len(got.MissingSources) != 1 || got.MissingSources[0].Code != tc.gap {
				t.Fatalf("unavailable source affected phase or guidance: %+v", got)
			}
		})
	}
}

func TestBoardTerminalObservationExpiresQuietly(t *testing.T) {
	now := time.Now()
	old := now.Add(-5*time.Minute - task.ActionObservationTTL - time.Second)
	recent := now.Add(-2 * task.ActionObservationTTL)
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
	run := ports.RunID(boardTestID("run", 1))
	binding := ports.ExecutionBinding{TaskID: ports.TaskID(boardTestID("task", 1)), RunID: &run}
	for _, tc := range []struct {
		name, gap string
		state     ports.TaskState
		updated   time.Time
		sample    bool
	}{
		{"passed after cutoff", "", "passed", old, true},
		{"completed after cutoff", "", "completed", old, true},
		{"stopped after cutoff", "", "stopped", old, true},
		{"cancelled without retained sample", "", "cancelled", old, false},
		{"completed in export window", "checkpoint_stale", "completed", recent, true},
		{"missing during export window", "checkpoint_unavailable", "completed", recent, false},
		{"running after cutoff", "checkpoint_stale", "running", old, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := boardView{authority: ports.ClusterBoardAuthorityView{Now: now,
				Nodes: map[ports.NodeID]ports.NodeObservation{node.Node: {Binding: node, Current: true, Ready: true}},
			}}
			if tc.sample {
				v.authority.Observations = map[ports.TaskID]ports.ClusterBoardObservation{binding.TaskID: {
					Node: node, ObservedAt: recent, BoardObservation: ports.BoardObservation{ExecutionBinding: binding,
						RunActive: true, ActiveWorker: new(true), ActiveWorkerAt: &now},
				}}
			}
			f := ports.ExecutionPhaseFacts{RawStatus: tc.state, TaskLifecycleTimes: ports.TaskLifecycleTimes{UpdatedAt: &tc.updated},
				ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: binding}}
			v.observe(&f, node, f.TaskID, tc.state == "running", nil, "")
			if f.ActiveWorker != nil || f.Run != nil || tc.sample && !record.Equal(f.LastObservedAt, &recent) ||
				tc.gap == "" && len(f.MissingSources) != 0 ||
				tc.gap != "" && (len(f.MissingSources) != 1 || f.MissingSources[0].Code != tc.gap) {
				t.Fatalf("unexpected expired observation: %+v", f)
			}
		})
	}
}

func boardProjectionLedger(t *testing.T, node ports.NodeBinding) (*sqlite.Local, *sql.DB, sqlite.ExecutionBoard) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ato.db")
	boardMust(t, sqlite.InitializeLocal(ctx, path))
	ledger, err := sqlite.OpenLocal(ctx, path, nil, node.Instance, false)
	boardMust(t, err)
	t.Cleanup(func() { ledger.Close() })
	db, err := sql.Open("sqlite", path)
	boardMust(t, err)
	t.Cleanup(func() { db.Close() })
	localBoard := sqlite.ExecutionBoard{Tasks: ledger, AuthorizeBinding: func(context.Context, ports.Caller, ports.TaskBinding, ports.Operation) (bool, error) {
		return true, nil
	}}
	return ledger, db, localBoard
}

func boardMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func boardLocalCard(t *testing.T, board sqlite.ExecutionBoard) ports.ExecutionCard {
	t.Helper()
	local, err := board.ReadExecutionBoard(t.Context(), ports.Caller{Authority: ports.LocalAuthority, Principal: "alice"}, ports.ExecutionBoardQuery{})
	boardMust(t, err)
	if len(local.Groups) != 1 {
		t.Fatalf("expected one local task, got %d", len(local.Groups))
	}
	return presentation.ProjectExecutionBoard(local).Groups[0].Root
}

func boardLedgerSample(t *testing.T, ledger *sqlite.Local, node ports.NodeBinding, observed time.Time) ports.ClusterBoardObservation {
	t.Helper()
	samples, err := ledger.BoardObservations(t.Context(), "")
	boardMust(t, err)
	if len(samples) != 1 {
		t.Fatalf("expected one exported sample, got %d", len(samples))
	}
	return ports.ClusterBoardObservation{Node: node, ObservedAt: observed, BoardObservation: samples[0]}
}

func boardSampleView(row ports.ClusterTask, sample ports.ClusterBoardObservation) boardView {
	return boardView{authority: ports.ClusterBoardAuthorityView{Now: sample.ObservedAt,
		Nodes:        map[ports.NodeID]ports.NodeObservation{sample.Node.Node: {Binding: sample.Node, Current: true, Ready: true}},
		Observations: map[ports.TaskID]ports.ClusterBoardObservation{row.Task.ID: sample},
	}}
}

func TestBoardPersistedHostFinalizationMatchesLocalCard(t *testing.T) {
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
	row := boardTestTask(1, node, "blocked")
	localID := row.Placement.LocalTaskID
	run := ports.RunID(boardTestID("run", 1))
	row.Snapshot.Document = json.RawMessage(fmt.Sprintf(
		`{"status":"blocked","reason":"HOST_FINALIZATION_PENDING","execution":{"run_id":%q},"active_run":{"run_id":%q,"state":"settled"}}`, run, run))
	ledger, db, localBoard := boardProjectionLedger(t, node)
	now := time.Now().UTC()
	at := record.Unix(now)
	_, err := db.ExecContext(t.Context(), `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,spec_json,spec_sha256,
		status,reason,stage_json,active_run_id,created_at,updated_at)
		VALUES(?, '/repo', '/repo/.git', 'base', 'branch', '{}', 'spec', 'blocked', ?,
			'{"stage_id":"host_finalization","state":"blocked"}', ?, ?, ?)`, localID, ports.ErrHostFinalizationPending, run, at, at)
	boardMust(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO runs(id,task_id,kind,phase,outcome,error_code,created_at,settled_at)
		VALUES(?,?,'initial','settled','blocked',?,?,?)`, run, localID, ports.ErrHostFinalizationPending, at, at)
	boardMust(t, err)

	local := boardLocalCard(t, localBoard)
	_, err = db.ExecContext(t.Context(), "UPDATE tasks SET origin_kind='cluster' WHERE id=?", localID)
	boardMust(t, err)
	sample := boardLedgerSample(t, ledger, node, now)
	v := boardSampleView(row, sample)
	cluster := presentation.ProjectExecutionPhase("", v.standalone(row).Root)
	for _, card := range []ports.ExecutionCard{local, cluster} {
		if card.RawStatus != "blocked" || card.RawReason != ports.ErrHostFinalizationPending ||
			card.DisplayPhase != ports.PhaseVerifying || card.Responsible != ports.ResponsibleExecutionHost || card.ActiveWorker != nil {
			t.Errorf("persisted handoff: %+v", card)
		}
	}
	v.authority.Now = now.Add(task.ActionObservationTTL + time.Second)
	if card := presentation.ProjectExecutionPhase("", v.standalone(row).Root); card.DisplayPhase != ports.PhaseBlocked {
		t.Errorf("stale handoff: %+v", card)
	}
}

func TestBoardWorkerExitExpiryMatchesLocalCard(t *testing.T) {
	for _, tc := range []struct {
		name, owner string
		status      ports.TaskState
		phase       ports.RunState
		wantPhase   ports.DisplayPhase
	}{
		{name: "settled", owner: "unknown", status: "blocked", phase: ports.RunSettled, wantPhase: ports.PhaseBlocked},
		{name: "unsettled", owner: "exited", status: "running", phase: ports.RunRunning, wantPhase: ports.PhaseUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
			row := boardTestTask(1, node, tc.status)
			localID := row.Placement.LocalTaskID
			run := ports.RunID(boardTestID("run", 1))
			ledger, db, localBoard := boardProjectionLedger(t, node)
			ctx := t.Context()
			setOrigin := func(origin string) {
				t.Helper()
				_, err := db.ExecContext(ctx, "UPDATE tasks SET origin_kind=? WHERE id=?", origin, localID)
				boardMust(t, err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			exitedAt := now.Add(-ports.WorkerActivityTTL / 2)
			_, err := db.ExecContext(ctx, `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,spec_json,spec_sha256,
				status,stage_json,active_run_id,created_at,updated_at)
				VALUES(?, '/repo', '/repo/.git', 'base', 'branch', '{}', 'spec', ?, '{"stage_id":"implement"}', ?, ?, ?)`,
				localID, tc.status, run, record.Unix(exitedAt), record.Unix(exitedAt))
			boardMust(t, err)
			var outcome, settledAt any
			if tc.phase == ports.RunSettled {
				outcome, settledAt = "blocked", record.Unix(exitedAt)
			}
			_, err = db.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
				VALUES(?,?,'initial',?,?,?,?)`, run, localID, tc.phase, outcome, record.Unix(exitedAt), settledAt)
			boardMust(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
				VALUES(?,?,'execution_board_phase',json_object('stage_run_id',?),?)`, localID, run, run, record.Unix(exitedAt))
			boardMust(t, err)
			if tc.phase == ports.RunRunning {
				if card := boardLocalCard(t, localBoard); card.DisplayPhase != ports.PhaseRunning {
					t.Fatalf("expected running card with a bound implement stage before recording the exit: %+v", card)
				}
			}
			_, err = db.ExecContext(ctx, `INSERT INTO watchdog_state(task_id,revision,run_id,status,sampled_at,evidence_complete,metrics_json)
				SELECT id,revision,active_run_id,status,?,1,
					json_object('metric_version',1,'source_instance',?,'execution','exited','owner_disposition',?)
				FROM tasks WHERE id=?`, record.Unix(exitedAt), node.Instance, tc.owner, localID)
			boardMust(t, err)

			local := boardLocalCard(t, localBoard)
			setOrigin("cluster")
			v := boardSampleView(row, boardLedgerSample(t, ledger, node, now))
			compare := func(local ports.ExecutionCard, at, clusterAt *time.Time) {
				t.Helper()
				f := v.standalone(row).Root
				cluster := presentation.ProjectExecutionPhase("", f)
				if at == nil && f.Run != nil || at != nil && (f.Run == nil || f.Run.Active || f.Run.Stage != "implement") ||
					!record.Equal(cluster.ActiveWorkerAt, clusterAt) || !record.Equal(local.ActiveWorkerAt, at) ||
					cluster.Activity != local.Activity || !record.Equal(cluster.ActiveWorker, local.ActiveWorker) ||
					cluster.DisplayPhase != tc.wantPhase || local.DisplayPhase != tc.wantPhase {
					t.Fatalf("worker exit diverged at %s: local=%+v cluster=%+v", v.authority.Now, local, cluster)
				}
				if at != nil && (local.Activity != "exited" || !record.Equal(local.ActiveWorker, new(false))) ||
					at == nil && (local.Activity != "" || local.ActiveWorker != nil) {
					t.Fatalf("unexpected exit at %s: %+v", v.authority.Now, local)
				}
			}
			compare(local, &exitedAt, &exitedAt)

			// Advance the cluster read clock without refreshing its checkpoint.
			// Age the SQLite witness by the same amount for the wall-clock local reader.
			elapsed := 3 * ports.WorkerActivityTTL / 4
			v.authority.Now = now.Add(elapsed)
			if !boardFresh(v.authority.Now, now, task.ActionObservationTTL) {
				t.Fatal("checkpoint expired before the worker TTL assertion")
			}
			setOrigin("cli")
			aged := exitedAt.Add(-elapsed)
			_, err = db.ExecContext(ctx, "UPDATE watchdog_state SET sampled_at=? WHERE task_id=?", record.Unix(aged), localID)
			boardMust(t, err)
			local = boardLocalCard(t, localBoard)
			if tc.phase == ports.RunSettled {
				compare(local, &aged, &exitedAt)
			} else {
				compare(local, nil, nil)
			}
			v.authority.Now = now.Add(task.ActionObservationTTL + time.Second)
			if stale := v.standalone(row).Root; stale.Activity != "" || stale.ActiveWorker != nil || stale.Run != nil {
				t.Fatalf("stale checkpoint retained worker facts: %+v", stale)
			}
		})
	}
}

func TestBoardKeepsEventTimesFromFastNode(t *testing.T) {
	now := time.Now()
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
	run := ports.RunID(boardTestID("run", 1))
	binding := ports.ExecutionBinding{TaskID: ports.TaskID(boardTestID("task", 1)), RunID: &run}
	stage, opened := now.Add(40*time.Second), now.Add(45*time.Second)
	q := ports.RequestID(boardTestID("request", 1))
	occurrence := task.BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAnswer, TaskID: binding.TaskID, RunID: &run, QuestionID: q})
	v := boardView{authority: ports.ClusterBoardAuthorityView{
		Nodes:        map[ports.NodeID]ports.NodeObservation{node.Node: {Binding: node, Current: true, Ready: true}},
		Observations: make(map[ports.TaskID]ports.ClusterBoardObservation),
	}}
	for _, receipt := range []time.Time{now, now.Add(20 * time.Second)} {
		v.authority.Now = receipt
		v.authority.Observations[binding.TaskID] = ports.ClusterBoardObservation{Node: node, ObservedAt: receipt,
			BoardObservation: ports.BoardObservation{ExecutionBinding: binding, RunActive: true,
				Stage: "host_finalization", StageSince: &stage, ActiveWorkerAt: &receipt,
				Questions: []ports.BoardQuestion{{ID: q, Occurrence: &occurrence, OpenedAt: &opened}},
			},
		}
		for _, questionsCurrent := range []bool{false, true} {
			f := ports.ExecutionPhaseFacts{Kind: ports.StandaloneTask, RawStatus: "running",
				ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: binding}}
			v.observe(&f, node, f.TaskID, questionsCurrent, nil, "")
			want := &stage
			if questionsCurrent {
				want = &opened
			}
			if !record.Equal(f.PhaseSince, want) {
				t.Fatalf("receipt %s, questions current %v: phase since %v, want %s", receipt, questionsCurrent, f.PhaseSince, want)
			}
		}
	}
}

func TestBoardRepairRequiresParentAllowlist(t *testing.T) {
	parentID := ports.TaskID(boardTestID("task", 1))
	w := ports.WorkerContract{Authorization: "Repair the authorized conflict", Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite}}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID}, Definition: ports.ParentDefinition{Spec: ports.FrozenSpec{Contract: w}}}
	def := ports.ChildDefinition{Spec: ports.FrozenSpec{Contract: w}}
	ch := ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(boardTestID("task", 2))}, State: "integration_conflict",
		Manifest: &ports.IntegrationManifest{Document: json.RawMessage(`{"conflict":{"previous_head":"before","commit":"incoming"}}`)}}
	key := record.ConflictKey(parentID, ch)
	doc, err := json.Marshal(map[string]any{"conflict_repairs": map[string]record.ConflictRepair{
		key: {Authorization: task.ConflictRepairAuthorization(w, w)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ch.Document = doc
	t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", string(parentID))
	if !boardRepairAuthorized(p, ch, def) {
		t.Fatal("matching repair authority denied")
	}
	t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", boardTestID("task", 3))
	if boardRepairAuthorized(p, ch, def) {
		t.Fatal("repair remained authorized after removing the parent")
	}
}

func boardInsightsTotal(buckets []ports.ExecutionInsightsBucket) (total int) {
	for _, bucket := range buckets {
		total += bucket.Count
	}
	return total
}
