package sqlite

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestExecutionBoardTimeUsesPersistedTaskAndMemberLifecycle(t *testing.T) {
	p, ctx, binding, _ := fixtureParentLaunch(t)
	t.Setenv("HOME", filepath.Dir(p.taskDB))
	s, err := OpenLocal(ctx, p.taskDB, fixtureCodec{}, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent, err := p.Parent(ctx, *binding.ParentID)
	must(err)
	standalone, err := s.Task(ctx, fixtureTask)
	must(err)
	board := ExecutionBoard{Tasks: s, Parents: p, Auth: boardTestAuth{rows: map[ports.TaskID]ports.TaskBinding{
		parent.Task.ID: parent.Task, binding.ID: parent.Children[0].Task, parent.Final.Task.ID: parent.Final.Task,
		fixtureTask: standalone.Summary.Task,
	}}}
	read := func() ports.ExecutionBoardGroup {
		t.Helper()
		return boardTestPage(t, ctx, board, ports.ExecutionBoardQuery{RootTaskID: &parent.Task.ID}).Groups[0]
	}
	group := read()
	child, final := group.Members[0], group.FinalAcceptance
	if group.Root.CreatedAt == nil || group.Root.UpdatedAt == nil || child.CreatedAt == nil || child.UpdatedAt == nil ||
		!child.CreatedAt.Equal(*group.Root.CreatedAt) || !child.UpdatedAt.After(*child.CreatedAt) ||
		final == nil || !record.Equal(final.CreatedAt, final.UpdatedAt) || !record.Equal(final.CreatedAt, child.CreatedAt) {
		t.Fatalf("admission and member checkpoint times: %+v %+v %+v", group.Root.TaskLifecycleTimes, child.TaskLifecycleTimes, final)
	}
	state, err := record.Decode[record.Object](string(parent.Document))
	must(err)
	nodes := record.Get[map[string]record.Object](state, "nodes")
	must(nodes[child.ChildKey].Set("action_items", map[string]any{"observed_at": time.Now().UTC()}))
	must(state.Set("nodes", nodes))
	raw, err := record.JSON(state)
	must(err)
	after := parent
	after.Document = record.Document(raw)
	must(p.SaveTransition(ctx, ports.ParentTransition{Before: parent, After: after}))
	if got := read(); !record.Equal(got.Root.UpdatedAt, group.Root.UpdatedAt) || !record.Equal(got.Members[0].UpdatedAt, child.UpdatedAt) {
		t.Fatalf("observation advanced task update times: root %v member %v", got.Root.UpdatedAt, got.Members[0].UpdatedAt)
	}
	key := ports.RequestKey("board-time-member-input")
	input, err := p.AppendParentInput(ctx, parent.Children[0].Task,
		ports.RequestIntent{Caller: boardCaller, Operation: "input_add", Key: key, Digest: "fixture"},
		ports.InputAddRequest{Text: "Synthetic input", Key: &key})
	must(err)
	if got := read(); !record.Equal(got.Root.UpdatedAt, &input.At) || !record.Equal(got.Members[0].CreatedAt, child.CreatedAt) ||
		!record.Equal(got.Members[0].UpdatedAt, &input.At) ||
		!record.Equal(got.FinalAcceptance.UpdatedAt, final.UpdatedAt) {
		t.Fatalf("input replaced unrelated lifecycle times: %+v", got)
	}
	must(s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET created_at=11,updated_at=22 WHERE id=?`, fixtureTask)
		return err
	}))
	card := boardTestPage(t, ctx, board, ports.ExecutionBoardQuery{RootTaskID: new(fixtureTask)}).Groups[0].Root
	if card.CreatedAt == nil || card.UpdatedAt == nil || card.CreatedAt.Unix() != 11 || card.UpdatedAt.Unix() != 22 || card.LastObservedAt != nil {
		t.Fatalf("standalone task row times: %+v", card)
	}
}

func TestExecutionBoardOrderingSQLiteRootAndMemberPages(t *testing.T) {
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
		Definition: ports.ParentDefinition{Document: record.Document(`{"base_commit":"fixture-base","max_parallel":2,"order":["a","b","c","secret"],
			"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"a","spec":{}},{"id":"b","spec":{}},{"id":"c","spec":{}},{"id":"secret","spec":{}}]}`)},
		Request: ports.RequestIntent{Caller: boardCaller, Operation: ports.OpSubmit, Key: "board-time-pages", Digest: "fixture"},
	})
	must(err)
	root := parent.Task.ID
	ids := []ports.TaskID{"task-00000000000000000000000000000002", "task-00000000000000000000000000000003", "task-00000000000000000000000000000004"}
	visible := map[ports.TaskID]ports.TaskBinding{fixtureTask: standalone.Summary.Task, root: parent.Task, parent.Final.Task.ID: parent.Final.Task}
	for _, id := range ids {
		other := standalone
		other.Summary.Task.ID = id
		row, err := s.CreateTask(ctx, ports.TaskCreation{Task: other})
		must(err)
		visible[id] = row.Summary.Task
	}
	legacy, tie, hidden := ids[0], ids[1], ids[2]
	delete(visible, hidden)
	must(s.write(ctx, func(tx *sql.Tx) error {
		for id, times := range map[ports.TaskID][2]int{fixtureTask: {100, 300}, tie: {100, 100}, legacy: {0, 0}, hidden: {1000, 1000}} {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET created_at=?,updated_at=? WHERE id=?`, times[0], times[1], id); err != nil {
				return err
			}
		}
		return nil
	}))
	a, b, c := parent.Children[0].Task.ID, parent.Children[1].Task.ID, parent.Children[2].Task.ID
	for _, child := range parent.Children[:3] {
		visible[child.Task.ID] = child.Task
	}
	sec := func(n int64) *time.Time { return new(time.Unix(n, 0).UTC()) }
	must(p.write(ctx, func(tx *sql.Tx) error {
		row, err := p.parent(ctx, tx, root)
		if err != nil {
			return err
		}
		row.TaskTimes[a] = ports.TaskLifecycleTimes{CreatedAt: sec(90), UpdatedAt: sec(110)}
		row.TaskTimes[b] = ports.TaskLifecycleTimes{CreatedAt: sec(110), UpdatedAt: sec(90)}
		delete(row.TaskTimes, c)
		row.MarkTaskUpdated(root, *sec(200))
		state, err := row.EncodeState()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE workflows SET state_json=?,created_at=200,updated_at=200 WHERE id=?`, state, root)
		return err
	}))
	board := ExecutionBoard{Tasks: s, Parents: p, Auth: boardTestAuth{rows: visible}}
	for _, tc := range []struct {
		sort    ports.ExecutionBoardSort
		roots   []ports.TaskID
		members []ports.TaskID
	}{
		{ports.BoardCreatedNewest, []ports.TaskID{root, fixtureTask, tie, legacy}, []ports.TaskID{b, a, c}},
		{ports.BoardCreatedOldest, []ports.TaskID{fixtureTask, tie, root, legacy}, []ports.TaskID{a, b, c}},
		{ports.BoardUpdatedNewest, []ports.TaskID{fixtureTask, root, tie, legacy}, []ports.TaskID{a, b, c}},
		{ports.BoardUpdatedOldest, []ports.TaskID{tie, root, fixtureTask, legacy}, []ports.TaskID{b, a, c}},
	} {
		t.Run(string(tc.sort), func(t *testing.T) {
			query := ports.ExecutionBoardQuery{Sort: tc.sort, Limit: 1, MemberLimit: 1}
			var roots, members []ports.TaskID
			for range tc.roots {
				page := boardTestPage(t, ctx, board, query)
				group := page.Groups[0]
				roots = append(roots, group.Root.TaskID)
				if group.Root.TaskID == legacy && (group.Root.CreatedAt != nil || group.Root.UpdatedAt != nil) {
					t.Fatal("filled missing legacy values")
				}
				if group.Root.TaskID == root {
					memberQuery := ports.ExecutionBoardQuery{Sort: tc.sort, Limit: 1, MemberLimit: 1, RootTaskID: &root}
					for range tc.members {
						members = append(members, group.Members[0].TaskID)
						if group.FinalAcceptance == nil || group.Summary.TotalCount != 5 {
							t.Fatalf("group contract changed: %+v", group)
						}
						if group.NextMemberCursor == nil {
							break
						}
						memberQuery.MemberCursor = *group.NextMemberCursor
						group = boardTestPage(t, ctx, board, memberQuery).Groups[0]
					}
				}
				if page.NextCursor == nil {
					break
				}
				query.Cursor = *page.NextCursor
			}
			if !slices.Equal(roots, tc.roots) || !slices.Equal(members, tc.members) {
				t.Fatalf("roots %v members %v, want %v and %v", roots, members, tc.roots, tc.members)
			}
		})
	}
	q := ports.ExecutionBoardQuery{Sort: ports.BoardUpdatedNewest, Limit: 1, MemberLimit: 1}
	q.Cursor = *boardTestPage(t, ctx, board, q).NextCursor
	for _, changed := range []ports.ExecutionBoardQuery{
		{Sort: ports.BoardUpdatedOldest, Limit: 1, MemberLimit: 1, Cursor: q.Cursor},
		{Sort: q.Sort, Limit: 1, MemberLimit: 1, Cursor: q.Cursor, Search: "task:" + string(fixtureTask)},
		{Sort: q.Sort, Limit: 1, MemberLimit: 1, Cursor: q.Cursor, StandaloneOnly: true},
	} {
		if _, err := board.ReadExecutionBoard(ctx, boardCaller, changed); !record.Is(err, ports.ErrStaleRequest) {
			t.Fatalf("accepted cursor with changed query %+v: %v", changed, err)
		}
	}
	standaloneOnly := boardTestPage(t, ctx, board, ports.ExecutionBoardQuery{StandaloneOnly: true, Sort: ports.BoardCreatedNewest})
	if len(standaloneOnly.Groups) != 3 || standaloneOnly.Groups[0].Root.TaskID != fixtureTask {
		t.Fatalf("standalone scope: %+v", standaloneOnly)
	}
	must(s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET created_at=350 WHERE id=?`, tie)
		return err
	}))
	if got := boardTestPage(t, ctx, board, q); got.Groups[0].Root.TaskID != root {
		t.Fatalf("a change to the other date invalidated the order: %+v", got)
	}
	must(s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=350 WHERE id=?`, tie)
		return err
	}))
	if _, err := board.ReadExecutionBoard(ctx, boardCaller, q); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("accepted cursor after order changed: %v", err)
	}
}
