package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const taskGoalDDL = `
CREATE TABLE IF NOT EXISTS task_goal_links (
	task_id TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK (kind IN ('continues','related')),
	previous_task_id TEXT NOT NULL,
	anchor_task_id TEXT NOT NULL,
	anchor_spec_sha256 TEXT NOT NULL,
	task_spec_sha256 TEXT NOT NULL,
	covers_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS task_goal_previous ON task_goal_links(previous_task_id, task_id);`

const goalRelationLimit = 256

func goalTable(ctx context.Context, tx *sql.Tx) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='task_goal_links')").Scan(&exists)
	return exists, err
}

func goalLink(ctx context.Context, tx *sql.Tx, id ports.TaskID) (*ports.TaskGoalLink, error) {
	out := ports.TaskGoalLink{Task: id}
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT kind,previous_task_id,anchor_task_id,anchor_spec_sha256,task_spec_sha256,covers_json
		FROM task_goal_links WHERE task_id=?`, id).Scan(&out.Kind, &out.Previous, &out.Anchor, &out.AnchorSpec, &out.TaskSpec, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(raw), &out.Covers); err != nil || len(out.Covers) > ports.TaskGoalMappingLimit {
		return nil, record.Error(ports.ErrStateCorrupt)
	}
	return &out, nil
}

func (s *Local) TaskGoalLink(ctx context.Context, id ports.TaskID) (out *ports.TaskGoalLink, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		exists, err := goalTable(ctx, tx)
		if err != nil || !exists {
			return err
		}
		out, err = goalLink(ctx, tx, id)
		return err
	})
	return
}

func (s *Local) TaskGoalRelations(ctx context.Context, id ports.TaskID) (out []ports.TaskGoalEdge, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = goalRelations(ctx, tx, id)
		return err
	})
	return
}

func goalRelations(ctx context.Context, tx *sql.Tx, id ports.TaskID) ([]ports.TaskGoalEdge, error) {
	exists, err := goalTable(ctx, tx)
	if err != nil {
		return nil, err
	}
	// Both sides of a retry have native receipts. Retain broken references so
	// a local reader can detect a missing predecessor instead of inventing a root.
	query := `SELECT coalesce(json_extract(detail_json,'$.source.task_id'),''),
		coalesce(json_extract(detail_json,'$.replacement_task_id'),''),
		'retry',coalesce(json_extract(detail_json,'$.source.run_id'),'')
		FROM events WHERE task_id=?1 AND kind IN ('retry_predecessor','retry_replacement')`
	if exists {
		query += ` UNION ALL SELECT previous_task_id,task_id,kind,'' FROM task_goal_links WHERE task_id=?1 OR previous_task_id=?1`
	}
	history, err := hasTaskHistory(ctx, tx)
	if err != nil {
		return nil, err
	}
	if history {
		query += ` UNION ALL SELECT task_id,replacement,'supersedes','' FROM task_history AS h
			WHERE (task_id=?1 OR replacement=?1) AND action='supersede' AND axis='intent'
			AND id=(SELECT max(i.id) FROM task_history AS i WHERE i.task_id=h.task_id AND i.axis='intent')`
	}
	rows, err := readRows(ctx, tx, func(row scanner) (e ports.TaskGoalEdge, err error) {
		err = row.Scan(&e.From, &e.To, &e.Kind, &e.Run)
		return
	}, "SELECT DISTINCT * FROM ("+query+") ORDER BY 1,2,3,4 LIMIT ?2", id, goalRelationLimit+1)
	if len(rows) > goalRelationLimit {
		return nil, record.Error(ports.ErrInputLimit)
	}
	return rows, err
}

func (s *Local) RecordTaskGoalLink(ctx context.Context, link ports.TaskGoalLink) (ports.TaskGoalLink, error) {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, taskGoalDDL); err != nil {
			return err
		}
		existing, err := goalLink(ctx, tx, link.Task)
		if err != nil {
			return err
		}
		if existing != nil {
			if existing.Previous == link.Previous && existing.Kind == link.Kind && slices.Equal(existing.Covers, link.Covers) {
				link = *existing
				return nil
			}
			return record.Error(ports.ErrBindingChanged)
		}
		var digest ports.SHA256
		if err := tx.QueryRowContext(ctx, "SELECT spec_sha256 FROM tasks WHERE id=?", link.Task).Scan(&digest); err != nil {
			return err
		}
		if digest != link.TaskSpec {
			return record.Error(ports.ErrBindingChanged)
		}
		// The immediate write transaction serializes competing goal links and
		// history writes while checking whether the new edge closes a cycle.
		seen := map[ports.TaskID]bool{}
		pending := []ports.TaskID{link.Previous}
		for len(pending) > 0 {
			id := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if seen[id] {
				continue
			}
			if id == link.Task {
				return record.Error(ports.ErrBindingChanged)
			}
			if len(seen) >= ports.TaskGoalTaskLimit {
				return record.Error(ports.ErrInputLimit)
			}
			seen[id] = true
			edges, err := goalRelations(ctx, tx, id)
			if err != nil {
				return err
			}
			for _, edge := range edges {
				if edge.To == id && contract.ValidID(string(edge.From), "task") {
					pending = append(pending, edge.From)
				}
			}
		}
		raw, err := json.Marshal(link.Covers)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO task_goal_links(task_id,kind,previous_task_id,anchor_task_id,anchor_spec_sha256,task_spec_sha256,covers_json)
			VALUES(?,?,?,?,?,?,?)`, link.Task, link.Kind, link.Previous, link.Anchor, link.AnchorSpec, link.TaskSpec, string(raw))
		return err
	})
	return link, err
}

// GoalHistoricalCheck returns only receipt metadata. It never loads output,
// argv, or the historical input snapshot.
func (s *Local) GoalHistoricalCheck(ctx context.Context, id ports.TaskID, criterion string) (out *ports.TaskGoalEvidence, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		e := ports.TaskGoalEvidence{Task: id, Criterion: criterion, Source: ports.ProofHostCheck}
		err := tx.QueryRowContext(ctx, `SELECT c.run_id,c.product_id,c.receipt_id FROM checks c
			JOIN runs r ON r.id=c.run_id AND r.task_id=c.task_id
			WHERE c.task_id=? AND c.criterion_id=? ORDER BY r.rowid DESC,c.attempt DESC,c.id DESC LIMIT 1`, id, criterion).
			Scan(&e.Run, &e.Product, &e.Receipt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil {
			out = &e
		}
		return err
	})
	return
}

func (s *Local) GoalDecisions(ctx context.Context, id ports.TaskID) (out []ports.TaskGoalDecision, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readRows(ctx, tx, func(row scanner) (d ports.TaskGoalDecision, err error) {
			err = row.Scan(&d.Kind, &d.Run, &d.Event)
			return
		}, `SELECT kind,coalesce(run_id,''),id FROM events
			WHERE task_id=? AND kind IN ('question_answered','acceptance_recorded') ORDER BY id DESC LIMIT 8`, id)
		return err
	})
	return
}
