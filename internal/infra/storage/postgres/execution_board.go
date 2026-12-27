package postgres

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/jackc/pgx/v5"
)

// ClusterBoardAuthority reads the authorized authority and node summaries in
// one repeatable-read transaction. It makes a fixed number of bulk queries
// across the two authorities, including installations without collaboration.
func (s *Store) ClusterBoardAuthority(ctx context.Context, scope ports.ClusterBoardReadScope) (out ports.ClusterBoardAuthorityView, err error) {
	grants, err := record.JSON(scope.Repositories)
	if err != nil {
		return out, err
	}
	err = s.tx(ctx, true, true, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT transaction_timestamp(),
			GREATEST(COALESCE((SELECT max(revision) FROM ato_cluster.board_authority_phase),0),
				COALESCE((SELECT max(revision) FROM ato_cluster.board_observation),0))`).Scan(&out.Now, &out.Sequence); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, taskSelect+`
			WHERE ($1::jsonb->t.node_id->>t.repo)='true' ORDER BY t.task_id COLLATE "C"`, grants)
		if err != nil {
			return err
		}
		out.Tasks, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.ClusterTask, error) {
			task, err := s.scanTask(row)
			return task.ClusterTask, err
		})
		if err != nil {
			return err
		}
		rows, err = tx.Query(ctx, parentSelect+` WHERE id LIKE 'task-%'
			AND (owner=$1 OR $2) AND jsonb_typeof(spec->'bindings')='object' AND spec->'bindings'<>'{}'::jsonb
			AND NOT EXISTS (SELECT 1 FROM jsonb_object_keys(CASE WHEN jsonb_typeof(spec->'bindings')='object'
				THEN spec->'bindings' ELSE '{}'::jsonb END) AS n(node_id)
				WHERE ($3::jsonb->n.node_id->>(spec->>'repo_alias')) IS DISTINCT FROM 'true')
			ORDER BY id COLLATE "C"`, scope.Principal, scope.Human, grants)
		if err != nil {
			return err
		}
		out.Parents, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ports.ParentSnapshot, error) {
			parent, err := s.scanParent(row)
			return parent.ParentSnapshot, err
		})
		if err != nil {
			return err
		}
		roots := make([]ports.TaskID, 0, len(out.Tasks)+len(out.Parents))
		for _, task := range out.Tasks {
			roots = append(roots, task.Task.ID)
		}
		for _, parent := range out.Parents {
			roots = append(roots, parent.Task.ID)
		}
		out.Projects, err = s.boardProjects(ctx, tx, roots, scope.Principal)
		if err != nil {
			return err
		}
		ids := make([]ports.TaskID, 0, len(roots))
		for _, root := range roots {
			if project, linked := out.Projects[root]; !linked || project != "" {
				ids = append(ids, root)
			}
		}
		for _, p := range out.Parents {
			if project, linked := out.Projects[p.Task.ID]; linked && project == "" {
				continue
			}
			for _, member := range p.Children {
				ids = append(ids, member.Task.ID)
			}
			ids = append(ids, p.Final.Task.ID)
		}
		return s.boardSummaries(ctx, tx, ids, grants, &out)
	})
	return
}

const boardProjectsSQL = `
		SELECT l.root,CASE WHEN a.active=1 AND (w.owner=$1 OR m.role IN ('admin','member')
			OR (m.role='guest' AND sh.active=1 AND l.shared=1)) THEN i.project ELSE '' END
		FROM ato_collaboration.collab_task_links l
		JOIN ato_collaboration.collab_issues i ON i.id=l.issue
		JOIN ato_collaboration.collab_projects p ON p.id=i.project
		JOIN ato_collaboration.collab_workspaces w ON w.id=p.workspace
		LEFT JOIN ato_collaboration.collab_principals a ON a.id=$1
		LEFT JOIN ato_collaboration.collab_members m ON m.project=p.id AND m.principal=$1 AND m.active=1
		LEFT JOIN ato_collaboration.collab_issue_shares sh ON sh.issue=i.id AND sh.principal=$1
		WHERE l.is_primary=1 AND l.authority='cluster' AND l.control_id=$2 AND l.root=ANY($3)`

func (s *Store) boardProjects(ctx context.Context, tx pgx.Tx, roots []ports.TaskID, actor ports.PrincipalID) (map[ports.TaskID]ports.ProjectID, error) {
	projects := map[ports.TaskID]ports.ProjectID{}
	if len(roots) == 0 {
		return projects, nil
	}
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass('ato_collaboration.collab_meta') IS NOT NULL").Scan(&exists); err != nil || !exists {
		return projects, err
	}
	rows, err := tx.Query(ctx, boardProjectsSQL, actor, s.Cluster, roots)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var root ports.TaskID
		var project ports.ProjectID
		if err := rows.Scan(&root, &project); err != nil {
			return nil, err
		}
		projects[root] = project
	}
	return projects, rows.Err()
}

func (s *Store) boardSummaries(ctx context.Context, tx pgx.Tx, ids []ports.TaskID, grants string, out *ports.ClusterBoardAuthorityView) error {
	out.Nodes = map[ports.NodeID]ports.NodeObservation{}
	rows, err := tx.Query(ctx, `SELECT node_id,coalesce(instance_id,''),heartbeat,
			coalesce(heartbeat>transaction_timestamp()-interval '90 seconds',false),
			coalesce(capabilities->>'ato_runtime_ready'='true',false)
		FROM ato_cluster.nodes WHERE $1::jsonb ? node_id`, grants)
	if err != nil {
		return err
	}
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		n := ports.NodeObservation{Binding: ports.NodeBinding{Cluster: s.Cluster}}
		err := row.Scan(&n.Binding.Node, &n.Binding.Instance, &n.Heartbeat, &n.Current, &n.Ready)
		out.Nodes[n.Binding.Node] = n
		return struct{}{}, err
	})
	if err != nil {
		return err
	}
	out.Phases = map[ports.TaskID]ports.BoardAuthorityPhase{}
	rows, err = tx.Query(ctx, `SELECT task_id,state,run_id,generation,stop,phase_since
		FROM ato_cluster.board_authority_phase WHERE task_id=ANY($1)`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id ports.TaskID
		var p ports.BoardAuthorityPhase
		if err := rows.Scan(&id, &p.State, &p.RunID, &p.Generation, &p.Stop, &p.Since); err != nil {
			rows.Close()
			return err
		}
		out.Phases[id] = p
	}
	if err := rows.Err(); err != nil {
		return err
	}

	out.Observations = map[ports.TaskID]ports.ClusterBoardObservation{}
	rows, err = tx.Query(ctx, `SELECT b.task_id,b.node_id,b.instance_id,b.observed_at,b.sample
		FROM ato_cluster.board_observation b WHERE b.task_id=ANY($1) AND $2::jsonb ? b.node_id
		ORDER BY b.task_id,b.revision`, ids, grants)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id ports.TaskID
		var raw json.RawMessage
		o := ports.ClusterBoardObservation{Node: ports.NodeBinding{Cluster: s.Cluster}}
		if err := rows.Scan(&id, &o.Node.Node, &o.Node.Instance, &o.ObservedAt, &raw); err != nil {
			rows.Close()
			return err
		}
		if json.Unmarshal(raw, &o.BoardObservation) != nil {
			rows.Close()
			return record.Error(ports.ErrStateCorrupt)
		}
		prior, present := out.Observations[id]
		current := out.Nodes[o.Node.Node].Binding == o.Node
		if !present || current || out.Nodes[prior.Node.Node].Binding != prior.Node {
			out.Observations[id] = o
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return clearBoardSettledQuestions(ctx, tx, out.Observations)
}

func clearBoardSettledQuestions(ctx context.Context, tx pgx.Tx, samples map[ports.TaskID]ports.ClusterBoardObservation) error {
	byID := make(map[string]ports.TaskID)
	for task, sample := range samples {
		for _, question := range sample.Questions {
			if question.Occurrence != nil {
				byID[question.Occurrence.ID] = task
			}
		}
	}
	if len(byID) == 0 {
		return nil
	}
	doc, err := record.JSON(byID)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		WITH refs AS (SELECT key AS occurrence,value AS task FROM jsonb_each_text($1::jsonb))
		SELECT refs.occurrence FROM refs JOIN ato_cluster.commands c ON c.task_id=refs.task
		WHERE c.kind='answer' AND c.state='acknowledged' AND c.result#>>'{data,Detail,decision,occurrence,occurrence_id}'=refs.occurrence
		UNION
		SELECT refs.occurrence FROM refs JOIN ato_cluster.workflow_tasks m ON m.task_id=refs.task
		JOIN ato_cluster.workflow_commands c ON c.workflow_id=m.workflow_id
		WHERE c.operation='answer' AND c.state='acknowledged' AND c.result#>>'{data,Task,ID}'=refs.task
			AND c.result#>>'{data,Detail,decision,occurrence,occurrence_id}'=refs.occurrence`, doc)
	if err != nil {
		return err
	}
	settled, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range settled {
		task := byID[id]
		sample := samples[task]
		sample.Questions = slices.DeleteFunc(sample.Questions, func(q ports.BoardQuestion) bool {
			return q.Occurrence != nil && q.Occurrence.ID == id
		})
		samples[task] = sample
	}
	return nil
}
