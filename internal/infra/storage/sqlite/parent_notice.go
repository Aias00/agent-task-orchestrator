package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var noticeReason = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)

func parentException(kind ports.NoticeKind) bool {
	return kind == ports.NoticeParentBlocked || kind == ports.NoticeParentInput
}

// SampleParentException enqueues only a currently actionable local member.
// The parent transaction excludes STOP and generation changes until the
// independent task database commits the notification.
func (s *Local) SampleParentException(ctx context.Context, id ports.TaskID) error {
	return (LocalOutbox{Local: s}).SampleParentException(ctx, id)
}

func (s LocalOutbox) SampleParentException(ctx context.Context, id ports.TaskID) error {
	parents := s.Parents
	if parents == nil {
		var err error
		parents, err = OpenParents(ctx, s.path, s.codec, false)
		if err != nil {
			return err
		}
		defer parents.Close()
	}
	return parents.withParentNotice(ctx, id, func(p record.Parent, child ports.ChildSnapshot) error {
		var kind ports.NoticeKind
		switch child.State {
		case "blocked":
			kind = ports.NoticeParentBlocked
		case "waiting_input", "awaiting_acceptance":
			kind = ports.NoticeParentInput
		default:
			return nil
		}
		target := parentNoticeTarget(p)
		if target == nil || p.ParentNoticeRetained(child, kind) {
			return nil
		}
		return s.write(ctx, func(tx *sql.Tx) error {
			key, err := s.exceptionKey(ctx, tx, p, child, kind)
			if err != nil || key == "" {
				return err
			}
			// A task revision can change without opening another incident.
			// A retained send or ambiguous attempt for this run still owns delivery.
			withoutRevision := key[:strings.LastIndexByte(key, ':')]
			prefix := withoutRevision[:strings.LastIndexByte(withoutRevision, ':')+1]
			var retained bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifications
				WHERE task_id=? AND substr(dedupe_key,1,length(?))=?
				AND state IN ('pending','claimed','unknown','sent','muted'))`, id, prefix, prefix).Scan(&retained); err != nil || retained {
				return err
			}
			reason := record.Get[string](p.Nodes[child.Task.ChildName], "error")
			if !noticeReason.MatchString(reason) {
				reason = "HUMAN_REQUIRED"
				if kind == ports.NoticeParentBlocked {
					reason = "BLOCKED"
				}
			}
			body := fmt.Sprintf("ATO 父任务 %s 的阶段 %s（子任务 %s）需要处理，原因 %s。请查看父任务 status 和 inbox，通过父任务执行处理。", p.Task.ID, child.Task.ChildName, id, reason)
			if kind == ports.NoticeParentBlocked && child.RunID != nil {
				row, err := s.task(ctx, tx, id)
				if err != nil {
					return err
				}
				g, err := s.boardHostCheck(ctx, tx, row, child.RunID)
				if err != nil {
					return err
				}
				if g != nil {
					body += " " + g.Description()
				}
			}
			return insertNotice(ctx, tx, ports.Notification{Kind: kind, TaskID: id, Target: target, DedupeKey: key, Body: body})
		})
	})
}

func (s *Parents) withParentNotice(ctx context.Context, id ports.TaskID, action func(record.Parent, ports.ChildSnapshot) error) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		p, err := s.parentForNotice(ctx, tx, id)
		if err != nil || p.Task.ID == "" {
			return err
		}
		for _, child := range p.Children {
			if child.Task.ID == id {
				return action(p, child)
			}
		}
		if p.Final.Task.ID == id {
			return action(p, p.Final)
		}
		return record.Error(ports.ErrBindingChanged)
	})
}

func (s *Parents) parentForNotice(ctx context.Context, tx *sql.Tx, id ports.TaskID) (record.Parent, error) {
	var parentID ports.TaskID
	err := tx.QueryRowContext(ctx, "SELECT workflow_id FROM workflow_tasks WHERE task_id=?", id).Scan(&parentID)
	if errors.Is(err, sql.ErrNoRows) {
		return record.Parent{}, nil
	}
	if err != nil {
		return record.Parent{}, err
	}
	return s.parent(ctx, tx, parentID)
}

func parentNoticeTarget(p record.Parent) *string {
	origin := record.Get[[]*string](p.State, "origin")
	if p.Stop || p.Mirror || p.Backend != "local" || len(origin) != 2 ||
		origin[0] == nil || *origin[0] != "codex" || origin[1] == nil || !queueUUID.MatchString(*origin[1]) {
		return nil
	}
	return origin[1]
}

func (s *Local) exceptionKey(ctx context.Context, tx *sql.Tx, p record.Parent, child ports.ChildSnapshot, kind ports.NoticeKind) (string, error) {
	expected := child.State
	switch kind {
	case ports.NoticeParentBlocked:
		if expected != "blocked" {
			return "", nil
		}
	case ports.NoticeParentInput:
		if expected != "waiting_input" && expected != "awaiting_acceptance" {
			return "", nil
		}
	default:
		return "", nil
	}
	if child.RunID == nil || p.Status == "completed" || p.Status == "stopped" ||
		(expected == "awaiting_acceptance" && (child.Artifact == nil || child.Artifact.RunID != *child.RunID || child.Approval != nil)) {
		return "", nil
	}
	var rev ports.Revision
	err := tx.QueryRowContext(ctx, `SELECT revision FROM tasks t WHERE id=? AND origin_kind='child_task' AND stop_requested=0
		AND active_run_id=?
		AND ((status=? AND ?='blocked')
		  OR (status='waiting_input' AND ?='waiting_input' AND EXISTS(
			SELECT 1 FROM questions q WHERE q.task_id=t.id AND q.state='open' AND COALESCE(
				(SELECT e.run_id FROM events e WHERE e.task_id=q.task_id AND e.kind='question_opened'
				 AND json_extract(e.detail_json,'$.request_id')=q.id ORDER BY e.id DESC LIMIT 1),t.active_run_id)=t.active_run_id))
		  OR (?='awaiting_acceptance' AND status IN ('completed','awaiting_acceptance') AND EXISTS(
			SELECT 1 FROM runs r WHERE r.id=t.active_run_id AND r.task_id=t.id AND r.phase='settled' AND r.outcome='completed')))`,
		child.Task.ID, *child.RunID, expected, expected, expected, expected).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	t, err := s.task(ctx, tx, child.Task.ID)
	if err != nil {
		return "", err
	}
	if t.Summary.Task.Repository.Key != p.Task.Repository.Key || t.Summary.Task.Repository.Root != p.Task.Repository.Root {
		return "", nil
	}
	binding, err := watchdogBinding(ctx, tx, t)
	if err != nil {
		return "", err
	}
	if binding.Generation != nil && (*binding.Generation != child.Generation ||
		binding.ParentID == nil || *binding.ParentID != p.Task.ID || binding.ChildName != child.Task.ChildName) ||
		binding.Generation == nil && child.Generation != 0 {
		return "", nil
	}
	return fmt.Sprintf("%s:%s:%s:%d:%s:%d:%d", kind, p.Task.ID, child.Task.ID, child.Generation, *child.RunID, p.Epoch, rev), nil
}

// ParentBlockerDelivery also checks the execution ledger for observed local
// runs. Only a currently eligible exception can still be sampled by Observer.
func (s LocalOutbox) ParentBlockerDelivery(ctx context.Context, root ports.TaskID, binding ports.ExecutionBinding, target string, actor ports.PrincipalID) (out ports.InterventionDelivery, err error) {
	err = s.Parents.read(ctx, func(tx *sql.Tx) error {
		p, e := s.Parents.parent(ctx, tx, root)
		if e != nil {
			return e
		}
		var child *ports.ChildSnapshot
		out, child, _ = p.BlockerDelivery(binding, target, actor)
		if child == nil {
			return nil
		}
		return s.Local.read(ctx, func(tasks *sql.Tx) error {
			prefix := fmt.Sprintf("%s:%s:%s:%d:%s:%d:", ports.NoticeParentBlocked, root, child.Task.ID, child.Generation, *child.RunID, p.Epoch)
			out.Destination = "origin_codex"
			var reason *ports.ErrorCode
			var at float64
			key, err := s.exceptionKey(ctx, tasks, p, *child, ports.NoticeParentBlocked)
			if err != nil {
				return err
			}
			// Settled and ambiguous effects survive later revisions. Otherwise
			// prefer the currently eligible row above an obsolete claim.
			err = tasks.QueryRowContext(ctx, `SELECT state,error,updated_at FROM notifications
				WHERE task_id=? AND target_session=? COLLATE NOCASE AND substr(dedupe_key,1,length(?))=?
				ORDER BY CASE WHEN state='sent' THEN 0 WHEN state='unknown' THEN 1
					WHEN state='muted' THEN 2 WHEN dedupe_key=? THEN 3 ELSE 4 END,created_at DESC LIMIT 1`,
				child.Task.ID, target, prefix, prefix, key).Scan(&out.State, &reason, &at)
			if errors.Is(err, sql.ErrNoRows) {
				if key != "" {
					out.State, out.Reason = ports.NoticePending, "AWAITING_OBSERVER"
				}
				return nil
			}
			if err != nil {
				return err
			}
			out.At = new(record.Time(at))
			out.Reason = interventionError(out.State, reason)
			if key == "" && (out.State == ports.NoticePending || out.State == ports.NoticeClaimed) {
				out.State, out.Reason = ports.NoticeCancelled, "NOTICE_NOT_CURRENT"
			}
			return nil
		})
	})
	return
}
