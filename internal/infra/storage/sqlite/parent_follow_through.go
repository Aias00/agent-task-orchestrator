package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Parents) checkLocalFollowThrough(ctx context.Context, p *record.Parent) error {
	var members []ports.ChildSnapshot
	for _, c := range append(slices.Clone(p.Children), p.Final) {
		if c.RunID == nil || parentactivity.Classify(c).Revalidating {
			continue
		}
		switch c.State {
		case "passed":
			if len(p.Nodes[c.Task.ChildName]["last_revalidation"]) == 0 && len(p.FollowThrough) == 0 {
				continue
			}
			fallthrough
		case "blocked", "unknown", "waiting_input", "awaiting_acceptance":
			members = append(members, c)
		}
	}
	if len(members) == 0 {
		return nil
	}
	local, err := OpenLocal(ctx, s.taskDB, s.codec, "", true)
	if err != nil {
		return err
	}
	defer local.Close()
	p.FollowThroughExcluded = make(map[ports.TaskID]bool)
	p.FollowThroughFacts = make(map[ports.TaskID]record.FollowThroughFacts)
	return local.read(ctx, func(tx *sql.Tx) error {
		for _, c := range members {
			row, err := local.task(ctx, tx, c.Task.ID)
			if errors.Is(err, sql.ErrNoRows) || record.Is(err, ports.ErrNotFound) {
				p.FollowThroughExcluded[c.Task.ID] = true
				continue
			}
			if err != nil {
				return err
			}
			binding, err := watchdogBinding(ctx, tx, row)
			if err != nil {
				return err
			}
			if row.Stop || !record.Equal(row.active, c.RunID) ||
				binding.Generation != nil && (!record.Equal(binding.Generation, &c.Generation) || !record.Equal(binding.ParentID, &p.Task.ID) || binding.ChildName != c.Task.ChildName) ||
				binding.Generation == nil && c.Generation != 0 {
				p.FollowThroughExcluded[c.Task.ID] = true
				continue
			}
			node := p.Nodes[c.Task.ChildName]
			launchExhausted := p.ResumeLaunchFailures(c.Task.ChildName, c.RunID) > 0
			if launchExhausted {
				// The settled run is the resume source, so its historical reason
				// may differ from the scheduler's current launch failure.
				run, err := local.run(ctx, tx, row, *c.RunID)
				if err != nil {
					return err
				}
				if run.State != ports.RunSettled {
					p.FollowThroughExcluded[c.Task.ID] = true
					continue
				}
			} else if c.State == "blocked" && !localMemberBlockCurrent(row, node) {
				p.FollowThroughExcluded[c.Task.ID] = true
				continue
			}
			facts := record.FollowThroughFacts{}
			if p.WakeupMember(ctx) == c.Task.ID {
				facts.OpenQuestion, err = memberQuestionOpen(ctx, tx, c)
				if err != nil {
					return err
				}
			}
			var kind ports.NoticeKind
			switch c.State {
			case "waiting_input":
				if row.Summary.State != "waiting_input" {
					p.FollowThroughExcluded[c.Task.ID] = true
					continue
				}
				facts.Decision, err = followThroughDecision(ctx, tx, c.Task.ID, c.RunID, "", false)
				if err != nil {
					return err
				}
				kind = ports.NoticeParentInput
			case "awaiting_acceptance":
				if c.Artifact == nil || c.Approval != nil || row.Product == nil ||
					row.Product.ID != c.Artifact.ProductID || !record.Equal(&row.Product.Run.RunID, c.RunID) ||
					row.Summary.State != "completed" && row.Summary.State != "awaiting_acceptance" {
					p.FollowThroughExcluded[c.Task.ID] = true
					continue
				}
				kind = ports.NoticeParentInput
			case "blocked":
				kind = ports.NoticeParentBlocked
				if launchExhausted {
					break
				}
				if row.Summary.Blocker != nil && *row.Summary.Blocker == "REVIEW_CHANGES_REQUESTED" {
					facts.Decision, err = followThroughDecision(ctx, tx, c.Task.ID, c.RunID, ports.ReviewBudgetQuestion, false)
					if err != nil {
						return err
					}
				}
				handoff, err := local.hostCheckLedger(ctx, tx, row, 0)
				if err != nil {
					return err
				}
				facts.HostCheck = task.HostCheckTaskGuidance(handoff.HostCheckHandoff, row.TaskRecord, c.RunID)
			}
			p.FollowThroughFacts[c.Task.ID] = facts
			target := parentNoticeTarget(*p)
			if kind == "" || target == nil {
				continue
			}
			signal, err := local.parentExceptionNotice(ctx, tx, *p, c, kind, *target)
			if err != nil || signal.key == "" {
				if err != nil {
					return err
				}
				continue
			}
			var at float64
			n := ports.Notification{}
			err = tx.QueryRowContext(ctx, `SELECT state,receipt_id,updated_at,error FROM notifications
				WHERE task_id=? AND kind=? AND target_session=? COLLATE NOCASE AND (dedupe_key=? OR dedupe_key=? AND created_at>=?)
				ORDER BY CASE WHEN dedupe_key=? THEN 0 ELSE 1 END LIMIT 1`,
				c.Task.ID, kind, *target, signal.key, signal.legacy, signal.legacySince, signal.key).
				Scan(&n.State, &n.ReceiptID, &at, &n.Reason)
			if err == nil {
				n.UpdatedAt = record.Time(at)
				d := record.NoticeDelivery(n, "origin_codex")
				d.Reason = interventionError(d.State, n.Reason)
				facts.Delivery = &d
				p.FollowThroughFacts[c.Task.ID] = facts
			} else if err != sql.ErrNoRows {
				return err
			}
		}
		return nil
	})
}

func followThroughDecision(ctx context.Context, tx *sql.Tx, id ports.TaskID, run *ports.RunID, kind string, allowUnbound bool) (*record.FollowThroughDecision, error) {
	topic, questions, err := openDecision(ctx, tx, id, run, kind, allowUnbound)
	if err != nil {
		return nil, err
	}
	d := &record.FollowThroughDecision{Topic: topic, Questions: questions}
	if len(questions) > 0 || run == nil {
		return d, nil
	}
	var answered float64
	err = tx.QueryRowContext(ctx, `SELECT q.id,q.answered_at FROM questions q
		JOIN events e ON e.task_id=q.task_id AND json_extract(e.detail_json,'$.request_id')=q.id
		WHERE q.task_id=? AND q.state='answered' AND q.answered_at IS NOT NULL AND e.kind='question_opened'
		AND e.run_id=? AND (?='' OR q.kind=?) AND EXISTS(
			SELECT 1 FROM runs r WHERE r.task_id=q.task_id AND r.id=e.run_id AND r.phase='settled')
		ORDER BY q.answered_at DESC,e.id DESC LIMIT 1`, id, *run, kind, kind).
		Scan(&d.Answer, &answered)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	d.AnsweredAt = new(record.Time(answered))
	return d, nil
}

func (s *Parents) ReadParentFollowThrough(ctx context.Context, id ports.TaskID, actor ports.PrincipalID) (out []ports.NoticeFollowThrough, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		p, e := s.parent(ctx, tx, id)
		if e != nil || p.Mirror || p.Backend != "local" || actor != p.Task.Owner {
			return e
		}
		if e := s.checkLocalFollowThrough(ctx, &p); e != nil {
			return e
		}
		out = p.FollowThroughStatus(time.Now())
		return nil
	})
	return
}

func (s *Parents) FollowThroughParents(ctx context.Context, cursor *ports.TaskID) (out []ports.TaskID, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = followThroughParentIDs(ctx, tx, cursor, "state_json", "local")
		return err
	})
	return
}

func (s *Parents) SampleParentFollowThrough(ctx context.Context, id ports.TaskID, interval time.Duration) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, id)
		if err != nil || p.Mirror || p.Backend != "local" {
			return err
		}
		if err := s.checkLocalFollowThrough(ctx, &p); err != nil {
			return err
		}
		if !p.CaptureFollowThrough(time.Now().UTC(), interval) {
			return nil
		}
		return saveParentOutbox(ctx, tx, &p)
	})
}

func followThroughParentIDs(ctx context.Context, tx *sql.Tx, cursor *ports.TaskID, column, backend string) ([]ports.TaskID, error) {
	return readRows(ctx, tx, func(row scanner) (id ports.TaskID, err error) {
		err = row.Scan(&id)
		return
	}, `SELECT id FROM workflows WHERE id LIKE 'task-%' AND (? IS NULL OR id>?) AND NOT stop_requested
		AND json_extract(`+column+`,'$.status') NOT IN ('completed','stopped','notifying') AND json_extract(`+column+`,'$.backend')=?
		AND json_extract(`+column+`,'$.origin[0]') IN ('codex','dsh') AND json_extract(`+column+`,'$.origin[1]') IS NOT NULL
		AND COALESCE(json_extract(`+column+`,'$.cluster_mirror'),0)=0
		ORDER BY id LIMIT 100`, cursor, cursor, backend)
}
