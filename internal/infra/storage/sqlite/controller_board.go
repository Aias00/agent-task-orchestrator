package sqlite

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// A projection of the controller's frozen placement and phase, with a bounded
// node sample. Older v2 controllers acquire it on their first task write.
// Reading an older controller never initializes or backfills task state.
const controllerBoardDDL = `CREATE TABLE IF NOT EXISTS controller_board (
 task TEXT PRIMARY KEY, local_id TEXT NOT NULL, node TEXT NOT NULL,
 state TEXT NOT NULL, stop INTEGER NOT NULL, run TEXT, generation INTEGER,
 since_ns INTEGER NOT NULL, revision INTEGER NOT NULL,
 instance TEXT, received_ns INTEGER, cursor INTEGER, source_revision INTEGER, sample TEXT,
 UNIQUE(node,local_id))`

// BindProjectBoard identifies the optional collaboration store before a
// controller session is opened. A different process can enable it later.
func (s *Controller) BindProjectBoard(taskDB, controlID string) {
	s.projectTaskDB, s.projectControlID = taskDB, controlID
}

func (s *Controller) boardProjects(ctx context.Context, actor ports.PrincipalID, roots []ports.TaskID) (map[ports.TaskID]*ports.ProjectID, map[ports.TaskID]bool, error) {
	if s.Projects != nil {
		return s.Projects.boardProjects(ctx, actor, roots)
	}
	if s.projectTaskDB == "" {
		return nil, nil, nil
	}
	if _, err := os.Lstat(ProjectPath(s.projectTaskDB)); err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	store, err := OpenProjects(ctx, s.projectTaskDB, s.projectControlID, true)
	if err != nil {
		return nil, nil, err
	}
	defer store.Close()
	return store.boardProjects(ctx, actor, roots)
}

func (tx controllerTx) boardPhase(id, local ports.TaskID, node ports.NodeID, state ports.TaskState, stop bool,
	run *ports.RunID, generation *ports.Generation, now time.Time) error {
	return tx.exec(`INSERT INTO controller_board(task,local_id,node,state,stop,run,generation,since_ns,revision)
		VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?8)
		ON CONFLICT(task) DO UPDATE SET state=excluded.state,stop=excluded.stop,
		run=excluded.run,generation=excluded.generation,since_ns=excluded.since_ns,revision=excluded.revision
		WHERE (state,stop,run,generation) IS NOT (excluded.state,excluded.stop,excluded.run,excluded.generation)`,
		id, local, node, state, stop, run, generation, now.UnixNano())
}

func (tx controllerTx) parentPhases(p ports.ParentSnapshot) error {
	if err := tx.exec(controllerBoardDDL); err != nil {
		return err
	}
	now := controllerTime()
	if err := tx.boardPhase(p.Task.ID, p.Task.ID, "", p.Status, p.Stop, nil, nil, now); err != nil {
		return err
	}
	for _, member := range append(slices.Clone(p.Children), p.Final) {
		site := p.Definition.Placement(member.Task.ChildName, false)
		if err := tx.boardPhase(member.Task.ID, member.Task.ID, site, ports.TaskState(member.State), p.Stop, member.RunID, &member.Generation, now); err != nil {
			return err
		}
	}
	return nil
}

// Admit only evidence for the exact execution the authority has already
// checkpointed. Replayed or delayed heartbeats cannot restore an older run.
func (tx controllerTx) boardSamples(o ports.NodeObservation, receipt time.Time) error {
	if len(o.Board) == 0 {
		return nil
	}
	if err := record.ValidateBoardSamples(o.Board); err != nil {
		return err
	}
	if err := tx.exec(controllerBoardDDL); err != nil {
		return err
	}
	for _, sample := range record.BoardSamplesOnReceiptClock(o.Board, *o.ObservedAt, receipt) {
		raw, err := record.JSON(sample)
		if err != nil {
			return err
		}
		if err := tx.exec(`UPDATE controller_board SET sample=?1,instance=?2,received_ns=?3,revision=?3,cursor=?4,source_revision=?5
			WHERE node=?6 AND local_id=?7 AND run=?8 AND generation IS ?9
			AND (instance IS NOT ?2 OR cursor IS NULL OR (cursor,source_revision)<=(?4,?5))`,
			raw, o.Binding.Instance, receipt.UnixNano(), sample.Cursor, sample.Revision,
			o.Binding.Node, sample.TaskID, sample.RunID, sample.Generation); err != nil {
			return err
		}
	}
	return nil
}

// ClusterBoardAuthority reads tasks, workflows and execution evidence in a
// single pinned controller transaction. No execution site is contacted here.
func (s *Controller) ClusterBoardAuthority(ctx context.Context, scope ports.ClusterBoardReadScope) (out ports.ClusterBoardAuthorityView, err error) {
	grants, err := record.JSON(scope.Repositories)
	if err != nil {
		return out, err
	}
	out.Nodes = map[ports.NodeID]ports.NodeObservation{}
	out.Observations = map[ports.TaskID]ports.ClusterBoardObservation{}
	out.Phases = map[ports.TaskID]ports.BoardAuthorityPhase{}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		out.Now = controllerTime()
		for site := range scope.Repositories {
			if _, ok := s.nodes[site]; !ok {
				continue
			}
			node, err := s.node(tx, site)
			if err != nil {
				return err
			}
			out.Nodes[site] = node.NodeObservation
		}
		ids := map[ports.TaskID]bool{}
		out.Tasks, err = readRows(ctx, tx.Tx, func(row scanner) (ports.ClusterTask, error) {
			t, err := s.scanTask(row)
			ids[t.Task.ID] = true
			return t.ClusterTask, err
		}, "SELECT "+controllerTaskColumns+` FROM tasks t WHERE EXISTS
			(SELECT 1 FROM json_each(?1) n, json_each(n.value) r
			WHERE n.key=t.node AND r.key=t.repo AND r.value=1) ORDER BY id`, grants)
		if err != nil {
			return err
		}
		out.Parents, err = readRows(ctx, tx.Tx, func(row scanner) (ports.ParentSnapshot, error) {
			p, err := s.scanParent(row)
			ids[p.Task.ID], ids[p.Final.Task.ID] = true, true
			for _, ch := range p.Children {
				ids[ch.Task.ID] = true
			}
			return p.ParentSnapshot, err
		}, parentSelect+` WHERE id LIKE 'task-%' AND (owner=?1 OR ?2)
			AND EXISTS(SELECT 1 FROM json_each(spec,'$.bindings'))
			AND NOT EXISTS(SELECT 1 FROM json_each(spec,'$.bindings') b
				WHERE NOT EXISTS(SELECT 1 FROM json_each(?3) n, json_each(n.value) r
					WHERE n.key=b.key AND r.key=json_extract(spec,'$.repo_alias') AND r.value=1))
			ORDER BY id`, scope.Principal, scope.Human, grants)
		if err != nil || len(ids) == 0 {
			return err
		}
		if s.Projects != nil || s.projectTaskDB != "" {
			roots := make([]ports.TaskID, 0, len(out.Tasks)+len(out.Parents))
			for _, row := range out.Tasks {
				roots = append(roots, row.Task.ID)
			}
			for _, p := range out.Parents {
				roots = append(roots, p.Task.ID)
			}
			visible, hidden, err := s.boardProjects(ctx, scope.Principal, roots)
			if err != nil {
				return err
			}
			// The cluster projection distinguishes an unlinked task from
			// one whose primary link is no longer visible to the principal.
			out.Projects = make(map[ports.TaskID]ports.ProjectID, len(visible)+len(hidden))
			for id, project := range visible {
				out.Projects[id] = *project
			}
			for id := range hidden {
				out.Projects[id] = ""
				delete(ids, id)
			}
			for _, p := range out.Parents {
				if hidden[p.Task.ID] {
					delete(ids, p.Final.Task.ID)
					for _, child := range p.Children {
						delete(ids, child.Task.ID)
					}
				}
			}
		}
		return tx.boardSummaries(s.Cluster, ids, &out)
	})
	return out, err
}

func (tx controllerTx) boardSummaries(cluster ports.ClusterID, ids map[ports.TaskID]bool, out *ports.ClusterBoardAuthorityView) error {
	var exists bool
	if err := tx.QueryRowContext(tx.ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='controller_board')").Scan(&exists); err != nil || !exists {
		return err
	}
	visible, err := record.JSON(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(tx.ctx, `SELECT task,state,run,generation,stop,since_ns,revision,node,instance,received_ns,sample
		FROM controller_board WHERE task IN (SELECT key FROM json_each(?))`, visible)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id ports.TaskID
		var phase ports.BoardAuthorityPhase
		var since int64
		var revision ports.Revision
		var site ports.NodeID
		var instance *ports.InstanceID
		var receipt *int64
		var data []byte
		if err := rows.Scan(&id, &phase.State, &phase.RunID, &phase.Generation, &phase.Stop, &since, &revision,
			&site, &instance, &receipt, &data); err != nil {
			return err
		}
		phase.Since = time.Unix(0, since).UTC()
		out.Sequence = max(out.Sequence, revision)
		out.Phases[id] = phase
		if instance == nil || receipt == nil {
			continue
		}
		sample := ports.ClusterBoardObservation{Node: ports.NodeBinding{Cluster: cluster, Node: site, Instance: *instance}, ObservedAt: time.Unix(0, *receipt).UTC()}
		if json.Unmarshal(data, &sample.BoardObservation) != nil {
			return record.Error(ports.ErrStateCorrupt)
		}
		if ports.Equal(sample.Generation, phase.Generation) && ports.Equal(sample.RunID, phase.RunID) {
			out.Observations[id] = sample
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return tx.clearSettledQuestions(out.Observations)
}

func (tx controllerTx) clearSettledQuestions(samples map[ports.TaskID]ports.ClusterBoardObservation) error {
	for id, sample := range samples {
		open := sample.Questions[:0]
		for _, q := range sample.Questions {
			if q.Occurrence == nil {
				open = append(open, q)
				continue
			}
			var answered bool
			err := tx.QueryRowContext(tx.ctx, `SELECT EXISTS(
				SELECT 1 FROM commands WHERE task=?1 AND kind='answer' AND state='acknowledged'
					AND json_extract(body,'$.Result.data.Detail.decision.occurrence.occurrence_id')=?2
				UNION ALL SELECT 1 FROM workflow_tasks m JOIN workflow_commands c ON c.workflow_id=m.workflow_id
					WHERE m.task_id=?1 AND c.operation='answer' AND c.state='acknowledged'
					AND json_extract(c.result,'$.data.Task.ID')=?1 AND json_extract(c.result,'$.data.Detail.decision.occurrence.occurrence_id')=?2)`,
				id, q.Occurrence.ID).Scan(&answered)
			if err != nil {
				return err
			}
			if !answered {
				open = append(open, q)
			}
		}
		sample.Questions = open
		samples[id] = sample
	}
	return nil
}
