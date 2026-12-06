package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type boardTestAuth struct {
	rows  map[ports.TaskID]ports.TaskBinding
	human bool
}

func (a boardTestAuth) Authorize(_ context.Context, q ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if q.Task == nil {
		return ports.AuthorizedScope{}, record.Error(ports.ErrForbidden)
	}
	b, ok := a.rows[q.Task.TaskID]
	if !ok || q.Operation == ports.OpAnswer && !a.human {
		return ports.AuthorizedScope{}, record.Error(ports.ErrNotFound)
	}
	return ports.AuthorizedScope{Task: &b}, nil
}

var boardCaller = ports.Caller{Principal: "fixture", Authority: ports.LocalAuthority, Origin: ports.OriginREST}

func boardTestPage(t *testing.T, ctx context.Context, b ExecutionBoard, q ports.ExecutionBoardQuery) ports.ExecutionBoardPage {
	t.Helper()
	snapshot, err := b.ReadExecutionBoard(ctx, boardCaller, q)
	if err != nil {
		t.Fatal(err)
	}
	return execution.ProjectExecutionBoard(snapshot)
}

func checkBoardInsights(t *testing.T, page ports.ExecutionBoardPage, matching, standalone, inbox int) {
	t.Helper()
	if page.Insights == nil {
		t.Fatal("missing insights")
	}
	for _, scope := range []struct {
		counts []ports.ExecutionInsightsBucket
		want   int
	}{{page.Insights.Matching, matching}, {page.Insights.Standalone, standalone}, {page.Insights.Inbox, inbox}} {
		total := 0
		for _, bucket := range scope.counts {
			total += bucket.Count
		}
		if scope.counts == nil || total != scope.want {
			t.Fatalf("expected %d tasks, got %+v", scope.want, scope.counts)
		}
	}
}

func TestBoardLocalProjectionRunProofAndObserverAcrossReopen(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	t.Setenv("HOME", filepath.Dir(f.path))
	ctx := f.ctx
	binding := f.task.Summary.Task
	b := ExecutionBoard{Tasks: f.Local, Auth: boardTestAuth{rows: map[ports.TaskID]ports.TaskBinding{binding.ID: binding}, human: true}}
	read := func() ports.ExecutionCard {
		t.Helper()
		page := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{})
		if len(page.Groups) != 1 || page.Groups[0].ProjectID != nil {
			t.Fatalf("unexpected standalone page %+v", page)
		}
		return page.Groups[0].Root
	}
	queued := read()
	if queued.DisplayPhase != ports.PhaseQueued || queued.PhaseSince == nil || queued.RunID == nil || *queued.RunID != r2Run || queued.LastObservedAt != nil {
		t.Fatalf("queued %+v", queued)
	}
	f.claim(t, r2Run)
	if err := f.write(ctx, func(tx *sql.Tx) error {
		for _, event := range []struct {
			kind     string
			dispatch int
		}{{"worker_started", 1}, {"worker_process_observed", 1}, {"worker_process_observed", 1},
			{"worker_finished", 1}, {"worker_started", 2}, {"worker_finished", 2}} {
			if _, err := f.event(ctx, tx, binding.ID, &f.run.Binding.RunID, event.kind, map[string]int{"dispatch_id": event.dispatch}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	saveStage := func(stage string) {
		t.Helper()
		if err := f.SaveProgress(ctx, ports.RunProgress{Run: f.run.Binding, Stage: json.RawMessage(stage)}); err != nil {
			t.Fatal(err)
		}
	}
	saveStage(`{"stage_id":"implement","step":1}`)
	running := read()
	if running.DisplayPhase != ports.PhaseRunning || running.PhaseSince == nil || !running.PhaseSince.After(*queued.PhaseSince) ||
		running.ActiveWorker != nil || len(running.MissingSources) == 0 || running.WorkerStarts == nil || *running.WorkerStarts != 1 {
		t.Fatalf("running %+v", running)
	}
	saveStage(`{"stage_id":"implement","step":2}`)
	current, run, err := f.WatchdogTarget(ctx, binding.ID)
	if err != nil || run == nil {
		t.Fatalf("watchdog target %v %v", run, err)
	}
	at := time.Now().Add(-time.Second)
	sample := ports.WatchdogSample{Task: current.Summary.Task, Run: &run.Binding, Revision: current.Revision, At: at,
		State: ports.ObservationWitnessed, Detail: json.RawMessage(`{"execution":"quiet","owner_disposition":"live","stage":"implement","source_instance":"forged"}`)}
	if err := f.SaveWatchdog(ctx, sample, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.SaveWatchdog(ctx, sample, nil); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("duplicate sample result %v", err)
	}
	card := read()
	if !record.Equal(card.PhaseSince, running.PhaseSince) || card.LastObservedAt == nil || card.ActiveWorkerAt == nil ||
		card.ActiveWorker == nil || !*card.ActiveWorker || card.Activity != "quiet" ||
		card.LastObservedAt.Sub(at).Abs() > time.Microsecond {
		t.Fatalf("observation changed binding or phase start %+v", card)
	}
	if !record.Equal(card.CreatedAt, queued.CreatedAt) || !record.Equal(card.UpdatedAt, &current.Summary.Updated) {
		t.Fatalf("watchdog or run stage replaced the task row timestamps: %+v", card.TaskLifecycleTimes)
	}
	saveStage(`{"stage_id":"verify"}`)
	set, expected := f.openChecks(t)
	other, err := OpenLocal(ctx, f.path, fixtureCodec{}, "r2-fixture", false, f.inspector)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, writer := range []*Local{f.Local, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- writer.SaveChecks(ctx, set)
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	verified := read()
	if verified.DisplayPhase != ports.PhaseVerifying || verified.PhaseSince == nil || verified.ChecksPassedAt == nil ||
		verified.ChecksPassedAt.Before(*verified.PhaseSince) || verified.ProductID != expected.ID || verified.ActiveWorker != nil ||
		!record.Equal(verified.LastObservedAt, card.LastObservedAt) {
		t.Fatalf("verified %+v", verified)
	}
	for _, search := range []string{"task:" + string(binding.ID), "run:" + string(r2Run), "product:" + string(expected.ID)} {
		page := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{Search: search})
		if len(page.Groups) != 1 || !page.Groups[0].RootMatched {
			t.Fatalf("qualified search %q did not match the authorized binding: %+v", search, page)
		}
	}
	if page := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{Search: "error:" + string(expected.ID)}); len(page.Groups) != 0 {
		t.Fatalf("error search matched an unrelated product: %+v", page)
	}
	// A new check dispatch and save use a distinct attempt on the same run.
	f.run.Binding.Attempt++
	second, _ := f.openChecks(t)
	if got := read(); got.ChecksPassedAt != nil || got.ProductID != "" {
		t.Fatalf("superseded pass reached the board %+v", got)
	}
	if err := f.SaveChecks(ctx, second); err != nil {
		t.Fatal(err)
	}
	verified = read()
	if verified.ChecksPassedAt == nil {
		t.Fatal("latest checks were not projected")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenLocal(ctx, f.path, fixtureCodec{}, "r2-fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	b.Tasks = reopened
	persisted := read()
	if !record.Equal(persisted.PhaseSince, verified.PhaseSince) || !record.Equal(persisted.ChecksPassedAt, verified.ChecksPassedAt) ||
		persisted.ProductID != verified.ProductID || !record.Equal(persisted.LastObservedAt, verified.LastObservedAt) {
		t.Fatalf("reopened %+v", persisted)
	}
}

func TestExecutionBoardInsightsLocalInbox(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	t.Setenv("HOME", filepath.Dir(s.path))
	binding := task.Summary.Task
	auth := boardTestAuth{rows: map[ports.TaskID]ports.TaskBinding{binding.ID: binding}}
	b := ExecutionBoard{Tasks: s, Auth: auth}
	question, err := s.OpenQuestion(ctx, ports.Question{TaskID: binding.ID, Kind: "question", Text: "private synthetic question"}, nil)
	if err != nil || question.Occurrence == nil {
		t.Fatalf("open %+v %v", question, err)
	}
	again, err := s.OpenQuestion(ctx, question, nil)
	if err != nil || again.Occurrence.ID != question.Occurrence.ID {
		t.Fatalf("duplicate question changed binding %+v %v", again, err)
	}
	query := ports.ExecutionBoardQuery{AssignedToMe: true, Sort: ports.BoardUpdatedNewest}
	denied := boardTestPage(t, ctx, b, query)
	checkBoardInsights(t, denied, 0, 0, 0)
	if denied.AssignedCount != 0 || len(denied.Groups) != 0 {
		t.Fatalf("read-only caller received an answerable question %+v", denied)
	}
	auth.human = true
	b.Auth = auth
	page := boardTestPage(t, ctx, b, query)
	checkBoardInsights(t, page, 1, 1, 1)
	if got := page.Insights.Inbox[0]; got.DisplayPhase != ports.PhaseNeedsInput || got.Responsible != ports.ResponsibleHuman {
		t.Fatalf("wrong inbox bucket %+v", got)
	}
	if len(page.Groups) != 1 || page.AssignedCount != 1 {
		t.Fatalf("answerable question missing %+v", page)
	}
	card := page.Groups[0].Root
	if card.DisplayPhase != ports.PhaseNeedsInput || card.PhaseSince == nil || len(card.Questions) != 1 ||
		card.Questions[0].OccurrenceID != question.Occurrence.ID || !slices.Contains(card.AllowedActions, "answer") {
		t.Fatalf("wrong question card %+v", card)
	}
	wire, _ := json.Marshal(page)
	if strings.Contains(string(wire), question.Text) {
		t.Fatal("question body exposed by the summary")
	}
	if _, err := s.RecordAnswer(ctx, binding.ID, ports.AnswerRequest{QuestionID: question.ID, OccurrenceID: question.Occurrence.ID, Answer: "synthetic", Actor: boardCaller}); err != nil {
		t.Fatal(err)
	}
	if got := boardTestPage(t, ctx, b, query); got.AssignedCount != 0 || len(got.Groups) != 0 {
		t.Fatalf("answered question still in board %+v", got)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM events WHERE kind IN ('execution_board_phase','question_opened');
			UPDATE questions SET state='open',answer=NULL,answered_at=NULL`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	historical := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{})
	checkBoardInsights(t, historical, 1, 1, 0)
	if len(historical.Groups) != 1 || historical.AssignedCount != 0 {
		t.Fatalf("historical row missing or answerable %+v", historical)
	}
	card = historical.Groups[0].Root
	if card.PhaseSince != nil || card.LastObservedAt != nil || slices.Contains(card.AllowedActions, "answer") ||
		!slices.ContainsFunc(card.MissingSources, func(g ports.ActionItemGap) bool { return g.Code == "question_occurrence_unavailable" }) {
		t.Fatalf("historical card %+v", card)
	}
}

func TestExecutionBoardInsightsLocalPaginationAndAuthorization(t *testing.T) {
	p, ctx, _, _ := fixtureParentLaunch(t)
	t.Setenv("HOME", filepath.Dir(p.taskDB))
	s, err := OpenLocal(ctx, p.taskDB, fixtureCodec{}, "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	standalone, err := s.Task(ctx, fixtureTask)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := p.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: record.Document(`{"base_commit":"fixture-base","max_parallel":2,"order":["one","two","secret"],
			"parent":{"worker_contract":{"acceptance":[]}},"nodes":[
			{"id":"one","depends_on":["two","secret"],"spec":{"worker_contract":{"acceptance":[]}}},
			{"id":"two","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}},
			{"id":"secret","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]}`)},
		Request: ports.RequestIntent{Caller: boardCaller, Operation: ports.OpSubmit, Key: "board-parent", Digest: "board-fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := parent.Task.ID
	one, two, secret := parent.Children[0], parent.Children[1], parent.Children[2]
	authorized := map[ports.TaskID]ports.TaskBinding{
		fixtureTask: standalone.Summary.Task, root: parent.Task, one.Task.ID: one.Task, two.Task.ID: two.Task, parent.Final.Task.ID: parent.Final.Task,
	}
	b := ExecutionBoard{Tasks: s, Parents: p, Auth: boardTestAuth{rows: authorized}}
	query := ports.ExecutionBoardQuery{Limit: 1, MemberLimit: 1}
	first := boardTestPage(t, ctx, b, query)
	checkBoardInsights(t, first, 5, 1, 0)
	if len(first.Groups) != 1 || first.Groups[0].Root.TaskID != fixtureTask || first.NextCursor == nil {
		t.Fatalf("unexpected first page %+v", first)
	}
	query.Cursor = *first.NextCursor
	query.Limit = 2
	second := boardTestPage(t, ctx, b, query)
	if !reflect.DeepEqual(first.Insights, second.Insights) {
		t.Fatalf("root cursor changed insights: %+v vs %+v", first.Insights, second.Insights)
	}
	if len(second.Groups) != 1 || second.NextCursor != nil {
		t.Fatalf("unexpected second page %+v", second)
	}
	g := second.Groups[0]
	if g.Root.TaskID != root || g.Root.PhaseSince == nil || g.Root.DisplayPhase != ports.PhaseQueued || g.Summary.ChildCount != 2 ||
		g.Summary.TotalCount != 4 || g.Summary.MatchedCount != 4 || g.Summary.MaxParallel != 2 || len(g.Members) != 1 ||
		g.FinalAcceptance == nil || g.NextMemberCursor == nil {
		t.Fatalf("incorrect parent scope %+v", g)
	}
	wire, _ := json.Marshal(second)
	if strings.Contains(string(wire), string(secret.Task.ID)) || strings.Contains(string(wire), "secret") {
		t.Fatal("hidden child entered the visible projection")
	}
	projected := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{RootTaskID: &root, Search: "task:" + string(one.Task.ID)})
	checkBoardInsights(t, projected, 1, 0, 0)
	if projected.Groups[0].RootMatched || projected.Insights.Matching[0].DisplayPhase != ports.PhaseWaitingDependency {
		t.Fatalf("unmatched parent in member search: %+v", projected)
	}
	if len(projected.Groups) != 1 || len(projected.Groups[0].Members) != 1 {
		t.Fatalf("member search: %+v", projected)
	}
	if got := projected.Groups[0].Members[0].PlannedHandoffs; len(got) != 1 || got[0].Provider != "two" || got[0].Status != "coarse" {
		t.Fatalf("authorized preflight rows %+v", got)
	}
	query.Cursor, query.RootTaskID, query.MemberCursor = "", &root, *g.NextMemberCursor
	query.MemberLimit = 2
	continuation := boardTestPage(t, ctx, b, query)
	checkBoardInsights(t, continuation, 4, 0, 0)
	last := continuation.Groups[0]
	if len(last.Members) != 1 || last.Members[0].TaskID == g.Members[0].TaskID || last.NextMemberCursor != nil || last.Summary.TotalCount != 4 {
		t.Fatalf("invalid member continuation %+v", last)
	}
	query.RootTaskID = &standalone.Summary.Task.ID
	if _, err := b.ReadExecutionBoard(ctx, boardCaller, query); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("cross-root cursor returned %v", err)
	}
	noMatch := ports.ExecutionBoardQuery{RootTaskID: &root, Search: "no matching fixture card"}
	snapshot, err := b.ReadExecutionBoard(ctx, boardCaller, noMatch)
	if err != nil || len(snapshot.Groups) != 1 {
		t.Fatalf("visible root with zero matches: %+v, %v", snapshot, err)
	}
	empty := snapshot.Groups[0]
	if empty.Root.TaskID != root || empty.RootMatched || empty.Summary.MatchedCount != 0 ||
		empty.Members == nil || len(empty.Members) != 0 || empty.FinalAcceptance != nil || empty.NextMemberCursor != nil {
		t.Fatalf("zero-match group: %+v", empty)
	}
	if err := p.RequestParentStop(ctx, root, parent.Epoch); err != nil {
		t.Fatal(err)
	}
	stopped := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{RootTaskID: &root})
	if got := stopped.Groups[0].Root; got.DisplayPhase != ports.PhaseStopping || got.PhaseSince == nil ||
		!got.PhaseSince.After(*g.Root.PhaseSince) {
		t.Fatalf("stop transition %+v", got)
	}
	delete(authorized, root)
	if _, err := b.ReadExecutionBoard(ctx, boardCaller, noMatch); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("hidden root with zero matches returned %v", err)
	}
	checkBoardInsights(t, boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{}), 1, 1, 0)
}

func TestExecutionBoardLocalBatchHonorsGuestAndPrincipalGrants(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(MigrateProjects(ctx, s.path, "board"))
	store, err := OpenProjects(ctx, s.path, "board", false)
	must(err)
	defer store.Close()
	private := task.Summary.Task.ID
	const shared = ports.TaskID("shared-parent")
	const unsharedIssue = ports.TaskID("private-issue")
	const localOwned = ports.TaskID("local-owned")
	const child = ports.TaskID("child-task")
	const foreign = ports.TaskID("foreign-control")
	const standalone = ports.TaskID("standalone")
	must(store.db.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO collab_principals VALUES ('owner','human',1),('member','human',1),('guest','human',1),('inactive','human',0),('@local','human',1);
			INSERT INTO collab_workspaces VALUES ('workspace','Workspace','owner'),('local-workspace','Local','@local');
			INSERT INTO collab_projects VALUES ('project','workspace','Project','[]'),('local-project','local-workspace','Local','[]');
			INSERT INTO collab_members VALUES ('project','member','member',1),('project','guest','guest',1),
				('project','inactive','member',1),('project','@local','guest',1);
			INSERT INTO collab_issues VALUES ('open','project',1,1,'Open','','triage','','{}'),
				('closed','project',2,1,'Closed','','triage','','{}'),('local','local-project',3,1,'Local','','triage','','{}');
			INSERT INTO collab_issue_shares VALUES ('open','guest',1),('open','@local',1),('closed','@local',0);
			INSERT INTO collab_task_links VALUES
				('open','local','board',?1,'delivery',1,0,'','owner','owner'),
				('open','local','board',?2,'delivery',1,1,'','owner','owner'),
				('closed','local','board',?3,'delivery',1,1,'','owner','owner'),
				('local','local','board',?4,'delivery',1,0,'','@local','@local'),
				('open','local','board',?5,'delivery',1,1,'','owner','owner'),
				('open','local','other',?6,'delivery',1,1,'','owner','owner');`, private, shared, unsharedIssue, localOwned, child, foreign)
		return err
	}))
	rows := map[ports.TaskID]boardLocalRow{private: {}, unsharedIssue: {}, localOwned: {}, child: {}, foreign: {}, standalone: {}}
	childRow := rows[child]
	childRow.Origin.Kind = "child_task"
	rows[child] = childRow
	for i := range 1100 {
		rows[ports.TaskID(fmt.Sprintf("unlinked-%d", i))] = boardLocalRow{}
	}
	parents := []record.Parent{{ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: shared}}}}
	board := ExecutionBoard{Tasks: s, Projects: store, Auth: boardTestAuth{rows: map[ports.TaskID]ports.TaskBinding{private: task.Summary.Task}}}
	for _, tc := range []struct {
		actor   ports.PrincipalID
		visible []ports.TaskID
		hidden  []ports.TaskID
	}{
		{"@local", []ports.TaskID{shared, localOwned}, []ports.TaskID{private, unsharedIssue}},
		{"guest", []ports.TaskID{shared}, []ports.TaskID{private, unsharedIssue, localOwned}},
		{"member", []ports.TaskID{private, shared, unsharedIssue}, []ports.TaskID{localOwned}},
		{"inactive", nil, []ports.TaskID{private, shared, unsharedIssue, localOwned}},
		{"missing", nil, []ports.TaskID{private, shared, unsharedIssue, localOwned}},
	} {
		t.Run(string(tc.actor), func(t *testing.T) {
			projects, hidden, err := board.boardProjects(ctx, ports.Caller{Principal: tc.actor}, rows, parents)
			if err != nil || len(projects) != len(tc.visible) || len(hidden) != len(tc.hidden) {
				t.Fatalf("visible = %v, hidden = %v, %v", projects, hidden, err)
			}
			for _, id := range tc.visible {
				want := ports.ProjectID("project")
				if id == localOwned {
					want = "local-project"
				}
				if got := projects[id]; got == nil || *got != want {
					t.Errorf("task %s project = %v, want %s", id, got, want)
				}
			}
			for _, id := range tc.hidden {
				if !hidden[id] {
					t.Errorf("task %s was visible", id)
				}
			}
		})
	}
	caller := ports.Caller{Principal: "@local", Authority: ports.LocalAuthority, Origin: ports.OriginCLI}
	if _, err := board.ReadExecutionBoard(ctx, caller, ports.ExecutionBoardQuery{RootTaskID: &private}); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("private guest link was returned by the board: %v", err)
	}
}

func TestExecutionBoardSQLiteCursorRejectsPolicyChanges(t *testing.T) {
	for _, sort := range []ports.ExecutionBoardSort{"", ports.BoardCreatedNewest} {
		t.Run(string(sort), func(t *testing.T) {
			ctx := t.Context()
			generation := uint64(1)
			board := ExecutionBoard{Tasks: &Local{}, PolicyGeneration: func(context.Context) uint64 { return generation }}
			root := ports.TaskID("task-1")
			groups := []boardGroup{
				{ExecutionBoardGroupSnapshot: ports.ExecutionBoardGroupSnapshot{Root: ports.ExecutionPhaseFacts{TaskID: root}},
					matched: []ports.ExecutionPhaseFacts{{TaskID: "task-3"}, {TaskID: "task-4"}}},
				{ExecutionBoardGroupSnapshot: ports.ExecutionBoardGroupSnapshot{Root: ports.ExecutionPhaseFacts{TaskID: "task-2"}}},
			}
			q := ports.ExecutionBoardQuery{Limit: 1, MemberLimit: 1, Sort: sort}
			first, err := board.boardPage(ctx, boardCaller, q, ports.ExecutionBoardSnapshot{}, groups)
			if err != nil || first.NextCursor == nil || len(first.Groups) != 1 || first.Groups[0].NextMemberCursor == nil {
				t.Fatalf("first page = %+v, %v", first, err)
			}
			q.Cursor = *first.NextCursor
			member := ports.ExecutionBoardQuery{RootTaskID: &root, MemberCursor: *first.Groups[0].NextMemberCursor, Limit: 2, MemberLimit: 2, Sort: sort}
			read := func(b ExecutionBoard, query ports.ExecutionBoardQuery, candidates []boardGroup) error {
				_, err := b.boardPage(ctx, boardCaller, query, ports.ExecutionBoardSnapshot{}, candidates)
				return err
			}
			if err := read(board, q, groups); err != nil {
				t.Fatalf("cursor failed in the same reader: %v", err)
			}
			if err := read(board, member, groups[:1]); err != nil {
				t.Fatalf("member cursor failed with new limits: %v", err)
			}
			other := board
			other.Tasks = &Local{}
			if err := read(other, q, groups); !record.Is(err, ports.ErrStaleRequest) {
				t.Fatalf("cursor accepted by another task reader: %v", err)
			}
			generation++
			if err := read(board, q, groups); !record.Is(err, ports.ErrStaleRequest) {
				t.Errorf("root cursor survived policy reload: %v", err)
			}
			if err := read(board, member, groups[:1]); !record.Is(err, ports.ErrStaleRequest) {
				t.Errorf("member cursor survived policy reload: %v", err)
			}
		})
	}
}

func TestExecutionBoardLocalReadersShareFallbackKeyAcrossConcurrentCopies(t *testing.T) {
	ctx := t.Context()
	board := ExecutionBoard{Tasks: &Local{}}
	const readers = 16
	keys := make(chan string, readers)
	for range readers {
		go func(b ExecutionBoard) { keys <- b.cursorKey(ctx, boardCaller) }(board)
	}
	want := <-keys
	if len(want) != 32 {
		t.Fatalf("fallback key length = %d", len(want))
	}
	for range readers - 1 {
		if <-keys != want {
			t.Fatal("concurrent reads selected different fallback keys")
		}
	}
}

func TestExecutionBoardInsightsLocalProjectOwnershipAndRevocation(t *testing.T) {
	s, ctx, row := fixtureLocal(t)
	t.Setenv("HOME", filepath.Dir(s.path))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(MigrateProjects(ctx, s.path, "board"))
	projects, err := OpenProjects(ctx, s.path, "board", false)
	must(err)
	defer projects.Close()
	app := application.Projects{Repository: projects}
	local := ports.Caller{Principal: "@local", Origin: ports.OriginCLI, Authority: ports.LocalAuthority}
	project, err := app.DefaultLocalProject(ctx, local, []ports.RepoAlias{"demo"})
	must(err)
	issue, err := app.CreateIssue(ctx, local, ports.CreateIssue{Key: "board-issue", Project: project.ID, Title: "Synthetic project", Objective: "Join by a saved task link"})
	must(err)
	root := row.Summary.Task.ID
	member := ports.ProjectMembership{Project: project.ID, Principal: boardCaller.Principal, Role: ports.ProjectMember, Active: true}
	must(projects.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := tx.PutPrincipal(ports.ProjectPrincipal{ID: boardCaller.Principal, Kind: ports.HumanPrincipal, Active: true}); err != nil {
			return err
		}
		if err := tx.PutMember(member); err != nil {
			return err
		}
		return tx.PutLink(ports.IssueTaskLink{
			Issue: issue.ID, Control: projects.Control(), Root: root, Purpose: "delivery", Primary: true, Owner: local.Principal, Actor: local.Principal,
		})
	}))
	b := ExecutionBoard{Tasks: s, Projects: projects, Auth: boardTestAuth{rows: map[ports.TaskID]ports.TaskBinding{root: row.Summary.Task}}}
	query := ports.ExecutionBoardQuery{ProjectID: &project.ID, Sort: ports.BoardCreatedOldest}
	page := boardTestPage(t, ctx, b, query)
	checkBoardInsights(t, page, 1, 0, 0)
	if len(page.Groups) != 1 || !record.Equal(page.Groups[0].ProjectID, &project.ID) || !slices.Equal(page.Filters.Projects, []ports.ProjectID{project.ID}) {
		t.Fatalf("linked project missing %+v", page)
	}
	view, err := app.SaveView(ctx, boardCaller, "board-time-view", ports.SavedIssueView{
		Project: project.ID, Name: "Oldest first", Layout: "list",
		Execution: &ports.SavedExecutionView{View: "board", GroupBy: "parent", Sort: string(query.Sort)},
	})
	must(err)
	views, err := app.Views(ctx, boardCaller, project.ID, "", 20)
	must(err)
	if len(views.Items) != 1 || views.Items[0].ID != view.ID || views.Items[0].Execution.Sort != string(query.Sort) {
		t.Fatalf("saved sort did not round trip: %+v", views)
	}
	member.Active = false
	must(projects.Write(ctx, func(tx ports.ProjectWriteTx) error { return tx.PutMember(member) }))
	page = boardTestPage(t, ctx, b, query)
	checkBoardInsights(t, page, 0, 0, 0)
	if len(page.Groups) != 0 || len(page.Filters.Projects) != 0 {
		t.Fatalf("revoked project entered the projection %+v", page)
	}
}

func TestBoardLocalProjectionProjectsOnlyCurrentMemberObservations(t *testing.T) {
	s, ctx, standalone := fixtureLocal(t)
	t.Setenv("HOME", filepath.Dir(s.path))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(InitializeParents(ctx, s.path))
	p, err := OpenParents(ctx, s.path, fixtureCodec{}, false)
	must(err)
	defer p.Close()
	parent, err := p.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: record.Document(`{"base_commit":"fixture-base","max_parallel":1,"order":["child"],
			"repo_root":"/fixture/repo","repo_key":"/fixture/repo/.git",
			"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"child","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]}`)},
		Request: ports.RequestIntent{Caller: boardCaller, Operation: ports.OpSubmit, Key: "member", Digest: "fixture"},
	})
	must(err)
	child, manifest := manifestFixture(t, standalone)
	binding := parent.Children[0].Task
	child.Summary.Task = binding
	child.Worktree.Task = binding
	child.Worktree.Path = filepath.Join(filepath.Dir(child.Worktree.Path), string(binding.ID))
	child.Worktree.Ref = "ato/" + string(binding.ID)
	_, err = s.CreateChildTask(ctx, child, manifest)
	must(err)
	advance := func(before ports.ParentSnapshot, generation ports.Generation, run *ports.RunID) ports.ParentSnapshot {
		t.Helper()
		cp, err := record.Decode[record.Object](string(before.Document))
		must(err)
		nodes := record.Get[map[string]record.Object](cp, "nodes")
		must(nodes["child"].Set("state", "waiting_input"))
		must(nodes["child"].Set("manifest", manifest.Document))
		must(nodes["child"].Set("generation", generation))
		must(nodes["child"].Set("run_id", run))
		must(cp.Set("nodes", nodes))
		after := before
		doc, err := record.JSON(cp)
		must(err)
		after.Document = record.Document(doc)
		must(p.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after}))
		updated, err := p.Parent(ctx, before.Task.ID)
		must(err)
		return updated
	}
	parent = advance(parent, 0, nil)
	question, err := s.OpenQuestion(ctx, ports.Question{TaskID: binding.ID, Kind: "question", Text: "Synthetic member question"}, nil)
	must(err)
	row, active, err := s.WatchdogTarget(ctx, binding.ID)
	must(err)
	if active != nil {
		t.Fatal("unexpected run on the prelaunch fixture")
	}
	at := time.Now().Add(-time.Second)
	must(s.SaveWatchdog(ctx, ports.WatchdogSample{Task: row.Summary.Task, Revision: row.Revision, At: at,
		State: ports.ObservationWitnessed, Detail: record.Document(`{"execution":"unknown"}`)}, nil))
	visible := map[ports.TaskID]ports.TaskBinding{parent.Task.ID: parent.Task, binding.ID: binding}
	b := ExecutionBoard{Tasks: s, Parents: p, Auth: boardTestAuth{rows: visible, human: true}}
	page := boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{})
	if len(page.Groups) != 1 || len(page.Groups[0].Members) != 1 || page.AssignedCount != 0 {
		t.Fatalf("prelaunch member cannot record a decision without a run %+v", page)
	}
	got := page.Groups[0].Members[0]
	if got.Generation == nil || *got.Generation != 0 || got.ActiveWorker != nil ||
		len(got.Questions) != 0 || question.Occurrence == nil ||
		!slices.ContainsFunc(got.MissingSources, func(g ports.ActionItemGap) bool { return g.Code == "question_binding_unavailable" }) {
		t.Fatalf("incorrect member projection %+v", got)
	}
	next := r2Next
	parent = advance(parent, 1, &next)
	visible[binding.ID] = parent.Children[0].Task
	page = boardTestPage(t, ctx, b, ports.ExecutionBoardQuery{})
	got = page.Groups[0].Members[0]
	if got.Generation == nil || *got.Generation != 1 || !record.Equal(got.RunID, &next) || len(got.Questions) != 0 ||
		got.ActiveWorker != nil || got.LastObservedAt == nil || page.AssignedCount != 0 ||
		!slices.ContainsFunc(got.MissingSources, func(g ports.ActionItemGap) bool { return g.Code == "execution_binding_unavailable" }) {
		t.Fatalf("previous generation leaked into current facts %+v", got)
	}
}
