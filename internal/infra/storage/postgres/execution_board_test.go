package postgres

import (
	"database/sql"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/projectsql"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	_ "modernc.org/sqlite"
)

func TestBoardProjectsSQLRequiresGuestIssueAndLinkShares(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, projectsql.Schema+`
		INSERT INTO collab_principals VALUES ('owner','human',1),('member','human',1),('guest','human',1),('inactive','human',0);
		INSERT INTO collab_workspaces VALUES ('workspace','Workspace','owner');
		INSERT INTO collab_projects VALUES ('project','workspace','Project','[]');
		INSERT INTO collab_members VALUES ('project','member','member',1),('project','guest','guest',1),('project','inactive','guest',1);
		INSERT INTO collab_issues VALUES ('open','project',1,1,'Open','','triage','','{}'),('closed','project',2,1,'Closed','','triage','','{}');
		INSERT INTO collab_issue_shares VALUES ('open','guest',1),('closed','guest',0),('open','inactive',1);
		INSERT INTO collab_task_links VALUES
			('open','cluster','control','shared','delivery',1,1,'','owner','owner'),
			('open','cluster','control','unshared','delivery',1,0,'','owner','owner'),
			('closed','cluster','control','private','delivery',1,1,'','owner','owner'),
			('open','cluster','other','foreign','delivery',1,1,'','owner','owner');`); err != nil {
		t.Fatal(err)
	}
	// Run the production visibility predicates without a PostgreSQL fixture.
	query := strings.NewReplacer("ato_collaboration.", "", "l.root=ANY($3)", "l.root IN (SELECT value FROM json_each($3))").Replace(boardProjectsSQL)
	for _, tc := range []struct {
		actor string
		want  map[string]string
	}{
		{"guest", map[string]string{"shared": "project", "unshared": "", "private": ""}},
		{"inactive", map[string]string{"shared": "", "unshared": "", "private": ""}},
		{"owner", map[string]string{"shared": "project", "unshared": "project", "private": "project"}},
		{"member", map[string]string{"shared": "project", "unshared": "project", "private": "project"}},
	} {
		t.Run(tc.actor, func(t *testing.T) {
			rows, err := db.QueryContext(ctx, query, tc.actor, "control", `["shared","unshared","private","foreign"]`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got := map[string]string{}
			for rows.Next() {
				var root, project string
				if err := rows.Scan(&root, &project); err != nil {
					t.Fatal(err)
				}
				got[root] = project
			}
			if err := rows.Err(); err != nil || !maps.Equal(got, tc.want) {
				t.Fatalf("board project visibility = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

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
		DROP INDEX ato_cluster.workflow_commands_workflow_seq;
		UPDATE ato_cluster.meta SET version=7,draining=false WHERE singleton`)
	must(err)
	if _, err := s.Migrate(ctx, true); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("migration without drain: %v", err)
	}
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.meta SET draining=true WHERE singleton`)
	must(err)
	if _, err := s.Migrate(ctx, true); !record.Is(err, ports.ErrBusy) {
		t.Fatalf("migration with pending work: %v", err)
	}
	completeMigrationFixtureTask(t, ctx, s, legacy)
	_, err = s.Pool.Exec(ctx, `TRUNCATE ato_cluster.board_authority_phase`)
	must(err)
	health, err := s.Migrate(ctx, true)
	must(err)
	var indexed, hasPhase bool
	must(s.Pool.QueryRow(ctx, `SELECT to_regclass('ato_cluster.workflow_commands_workflow_seq') IS NOT NULL,
		EXISTS(SELECT 1 FROM ato_cluster.board_authority_phase WHERE task_id=$1)`, legacy).Scan(&indexed, &hasPhase))
	if health.Schema == nil || *health.Schema != ports.PGSchemaVersion || !indexed || hasPhase {
		t.Fatalf("legacy migration: schema=%v, indexed=%v, phase=%v", health.Schema, indexed, hasPhase)
	}
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.meta SET draining=false WHERE singleton`)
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
