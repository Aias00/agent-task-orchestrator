package postgres

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestBoardObservationBatchFencesReplaysAndRetainsPhaseTime(t *testing.T) {
	s, ctx := testAuthority(t)
	const id = ports.TaskID("task-00000000000000000000000000000001")
	const local = ports.TaskID("task-00000000000000000000000000000002")
	a := fixtureAdmission("board-sample", id)
	a.Frozen.Placement.LocalTaskID = local
	if _, err := s.AdmitCommand(ctx, a); err != nil {
		t.Fatal(err)
	}
	run := ports.RunID("run-00000000000000000000000000000001")
	if _, err := s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET status='waiting_input',
		snapshot=jsonb_build_object('status','waiting_input','execution',jsonb_build_object('run_id',$1::text))
		WHERE task_id=$2`, run, id); err != nil {
		t.Fatal(err)
	}
	origin := a.Frozen.Placement.Node
	sample := ports.BoardObservation{ExecutionBinding: ports.ExecutionBinding{TaskID: local, RunID: &run},
		Revision: 5, Cursor: 10, ExecutionCount: 1}
	at := time.Now().UTC()
	publish := func(sample ports.BoardObservation, observed time.Time) {
		t.Helper()
		o := ports.NodeObservation{Binding: origin, Ready: true, Current: true, Capacity: 1,
			Repositories: []ports.RepoAlias{"fixture"}, ObservedAt: &observed, Runtime: &ports.RuntimeInstance{Binding: &origin},
			Board: []ports.BoardObservation{sample}}
		if err := s.RecordNodeHeartbeat(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	read := func() ports.ClusterBoardAuthorityView {
		t.Helper()
		scope := ports.ClusterBoardReadScope{Principal: "fixture",
			Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"node": {"fixture": true}}}
		view, err := s.ClusterBoardAuthority(ctx, scope)
		if err != nil || len(view.Tasks) != 1 || !view.Nodes["node"].Ready {
			t.Fatalf("authorize and read board batch: %+v, %v", view, err)
		}
		return view
	}
	publish(sample, at)
	first := read()
	if o := first.Observations[id]; o.Cursor != 10 || o.TaskID != local || !record.Equal(o.RunID, &run) ||
		first.Phases[id].State != "waiting_input" || first.Sequence == 0 {
		t.Fatalf("observation or transition missing: %+v", first)
	}
	replay := sample
	replay.Cursor--
	publish(replay, at.Add(time.Millisecond))
	if got := read(); got.Sequence != first.Sequence || got.Observations[id].Cursor != 10 {
		t.Fatalf("older cursor wrote projection: %+v", got)
	}
	other := ports.RunID("run-00000000000000000000000000000002")
	replay = sample
	replay.RunID = &other
	replay.Cursor++
	publish(replay, at.Add(2*time.Millisecond))
	if got := read(); got.Sequence != first.Sequence || !record.Equal(got.Observations[id].RunID, &run) {
		t.Fatalf("foreign run wrote projection: %+v", got)
	}
	sample.Cursor++
	publish(sample, at.Add(3*time.Millisecond))
	if got := read(); got.Sequence <= first.Sequence || got.Observations[id].Cursor != 11 ||
		!got.Phases[id].Since.Equal(first.Phases[id].Since) || !record.Equal(got.Observations[id].StageSince, first.Observations[id].StageSince) {
		t.Fatalf("refresh changed a transition timestamp: %+v", got)
	}
}

func TestBoardPostgresTaskLifecycleMigrationAndObservation(t *testing.T) {
	s, ctx := testAuthorityWithCapacity(t, 2)
	const legacy = ports.TaskID("task-00000000000000000000000000000001")
	const current = ports.TaskID("task-00000000000000000000000000000002")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.AdmitCommand(ctx, fixtureAdmission("legacy-board-time", legacy))
	must(err)
	_, err = s.Pool.Exec(ctx, `DROP TRIGGER board_task_update_time ON ato_cluster.tasks;
		ALTER TABLE ato_cluster.tasks DROP COLUMN task_updated_at;
		UPDATE ato_cluster.meta SET version=7`)
	must(err)
	_, err = s.Migrate(ctx, true)
	must(err)
	read := func(id ports.TaskID) ports.ClusterTask {
		t.Helper()
		row, err := s.ClusterTask(ctx, id)
		must(err)
		return row
	}
	if got := read(legacy); got.Lifecycle.CreatedAt == nil || got.Lifecycle.UpdatedAt != nil {
		t.Fatalf("missing legacy lifecycle changed during migration: %+v", got.Lifecycle)
	}
	newTask := fixtureAdmission("current-board-time", current)
	newTask.Frozen.Placement.LocalTaskID = current
	_, err = s.AdmitCommand(ctx, newTask)
	must(err)
	admitted := read(current).Lifecycle
	if admitted.CreatedAt == nil || !record.Equal(admitted.CreatedAt, admitted.UpdatedAt) {
		t.Fatalf("admission times: %+v", admitted)
	}
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET status='running',snapshot='{"updated_at":100,"execution":{"run_id":"fixture"}}'
		WHERE task_id=$1`, current)
	must(err)
	started := read(current).Lifecycle
	if started.UpdatedAt == nil || !started.UpdatedAt.After(*admitted.UpdatedAt) || !record.Equal(started.CreatedAt, admitted.CreatedAt) {
		t.Fatalf("durable update must advance only last task update: %+v", started)
	}
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET snapshot=snapshot || '{"poll_sample":true}',
		observed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE task_id=$1`, current)
	must(err)
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET lease_until=NULL,updated_at=clock_timestamp() WHERE task_id=$1`, current)
	must(err)
	if after := read(current).Lifecycle; !record.Equal(after.UpdatedAt, started.UpdatedAt) {
		t.Fatalf("observation or lease movement changed the task timestamp: %+v", after)
	}
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET snapshot=jsonb_set(snapshot,'{updated_at}','101') WHERE task_id=$1`, current)
	must(err)
	if after := read(current).Lifecycle; after.UpdatedAt == nil || !after.UpdatedAt.After(*started.UpdatedAt) {
		t.Fatalf("persisted execution task change was missed: %+v", after)
	}
}
