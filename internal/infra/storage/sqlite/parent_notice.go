package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var noticeReason = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,79}$`)

func parentException(kind ports.NoticeKind) bool {
	return kind == ports.NoticeParentBlocked || kind == ports.NoticeParentInput
}

// Read the decision in the same transaction as sampling or the send fence.
// A question for another run cannot justify a new prompt to the operator.
func openDecision(ctx context.Context, tx *sql.Tx, id ports.TaskID, run *ports.RunID, kind string, allowUnbound bool) (string, []ports.RequestID, error) {
	questions, err := readRows(ctx, tx, scanQuestion, "SELECT "+questionFields+" FROM questions WHERE task_id=? AND state='open' AND (?='' OR kind=?)", id, kind, kind)
	if err != nil {
		return "", nil, err
	}
	var ids []ports.RequestID
	var topic string
	for _, q := range questions {
		if record.Equal(q.RunID, run) || q.RunID == nil && allowUnbound {
			ids = append(ids, q.ID)
			topic = notice.DecisionTopic(q)
		}
	}
	if len(ids) != 1 {
		topic = ""
	}
	slices.Sort(ids)
	return topic, ids, nil
}

// A host-check ASK can leave a run blocked while its action_policy question
// is still open. Check every bound question before replacing the original text.
func memberQuestionOpen(ctx context.Context, tx *sql.Tx, child ports.ChildSnapshot) (bool, error) {
	_, ids, err := openDecision(ctx, tx, child.Task.ID, child.RunID, "", false)
	return len(ids) != 0, err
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
			signal, err := s.parentExceptionNotice(ctx, tx, p, child, kind, *target)
			if err != nil || signal.key == "" {
				return err
			}
			if child.State == "awaiting_acceptance" {
				var covered bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notification_outbox n JOIN notification_routes r ON r.id=n.route_id
					WHERE r.root_id=? AND r.task_id=? AND r.channel='codex' AND r.target=? COLLATE NOCASE
					AND (n.state='sent' AND n.receipt<>'' OR n.state='uncertain' AND n.attempt<>'')
					AND json_extract(n.event,'$.kind')='manual_acceptance' AND json_extract(n.event,'$.run_id')=?
					AND json_extract(n.event,'$.generation')=? AND json_extract(n.event,'$.product_id')=?)`,
					p.Task.ID, id, *target, child.RunID, child.Generation, child.Artifact.ProductID).Scan(&covered)
				if err != nil || covered {
					return err
				}
			}
			prefix := signal.legacy[:strings.LastIndexByte(signal.legacy, ':')+1]
			var retained bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifications
				WHERE task_id=? AND target_session=? COLLATE NOCASE
				AND (dedupe_key=? OR (substr(dedupe_key,1,length(?))=?
					AND substr(dedupe_key,length(?)+1) NOT GLOB '*[^0-9]*' AND created_at>=?))
				AND state IN ('pending','claimed','unknown','sent','muted'))`,
				id, *target, signal.key, prefix, prefix, prefix, signal.legacySince).Scan(&retained); err != nil || retained {
				return err
			}
			// A revision change can invalidate an unsent claim without
			// changing the incident. Reuse only that pre-send cancellation
			// after sampling the same active signal under both ledgers.
			if _, err := tx.ExecContext(ctx, `UPDATE notifications SET state='pending',error=NULL,updated_at=?
                WHERE task_id=? AND kind=? AND target_session=? COLLATE NOCASE AND dedupe_key=?
                AND state='cancelled' AND error='PARENT_EXCEPTION_STALE' AND receipt_id IS NULL`,
				record.Now(), id, kind, *target, signal.key); err != nil {
				return err
			}
			return insertNotice(ctx, tx, ports.Notification{Kind: kind, TaskID: id, Target: target, DedupeKey: signal.key, Body: signal.body, Category: signal.category})
		})
	})
}

type parentExceptionSignal struct {
	hostCheck         *ports.HostCheckGuidance
	key, legacy, body string
	category          ports.NoticeCategory
	// Legacy keys carried a task revision. Lease transitions can change
	// the required action without advancing that revision.
	legacySince float64
}

func localMemberBlockCurrent(row taskRow, node record.Object) bool {
	return record.Get[string](node, "run_outcome") != "blocked" ||
		row.Summary.State == "blocked" && record.Equal(row.Summary.Blocker, record.Get[*ports.ErrorCode](node, "run_error"))
}

// parentExceptionNotice is used under the same authority fences for capture
// and send intent. It compares the active facts from the execution ledger.
func (s *Local) parentExceptionNotice(ctx context.Context, tx *sql.Tx, p record.Parent, child ports.ChildSnapshot, kind ports.NoticeKind, target string) (parentExceptionSignal, error) {
	legacy, err := s.exceptionKey(ctx, tx, p, child, kind)
	signal := parentExceptionSignal{legacy: legacy}
	if err != nil || legacy == "" {
		return signal, err
	}
	id := child.Task.ID
	node := p.Nodes[child.Task.ChildName]
	reason := record.Get[string](node, "error")
	if !noticeReason.MatchString(reason) {
		reason = "HUMAN_REQUIRED"
		if kind == ports.NoticeParentBlocked {
			reason = "BLOCKED"
		}
	}
	code := ports.ErrorCode(reason)
	var facts ports.NoticeEvidence
	var guidance *ports.HostCheckGuidance
	var questions []ports.RequestID
	var product ports.ProductID
	switch child.State {
	case "blocked":
		if p.ResumeLaunchFailures(child.Task.ChildName, child.RunID) > 0 {
			if opened := record.Get[*time.Time](node, "state_at"); opened != nil {
				signal.legacySince = record.Unix(*opened)
			}
			break
		}
		row, err := s.task(ctx, tx, id)
		if err != nil {
			return signal, err
		}
		if !localMemberBlockCurrent(row, node) {
			return signal, nil
		}
		if row.stage != nil && row.Summary.Blocker != nil && *row.Summary.Blocker == code {
			facts = notice.Settled(record.Document(*row.stage), child.RunID, code)
		}
		if row.Summary.Blocker != nil && *row.Summary.Blocker == "REVIEW_CHANGES_REQUESTED" {
			// A reply closes this decision even while the run is still blocked
			// awaiting explicit resume. A missing projection cannot reopen it.
			_, questions, err = openDecision(ctx, tx, id, child.RunID, ports.ReviewBudgetQuestion, false)
			if err != nil {
				return signal, err
			}
			if len(questions) == 0 {
				closed, err := reviewBudgetClosed(ctx, tx, id, *child.RunID)
				if err != nil || closed {
					return signal, err
				}
				if facts.ReviewBudget {
					facts.ReviewBudget, facts.Decision = false, "unconfirmed"
				}
			} else {
				facts.Reason, facts.ReviewBudget = code, true
				signal.category = ports.NoticeDecisionCategory
			}
		}
		handoff, err := s.hostCheckLedger(ctx, tx, row, 0)
		if err != nil {
			return signal, err
		}
		signal.hostCheck = task.HostCheckTaskGuidance(handoff.HostCheckHandoff, row.TaskRecord, child.RunID)
		if g := signal.hostCheck; g != nil && g.Phase != "" {
			guidance = g
			if len(handoff.Leases) > 0 {
				lease := handoff.Leases[len(handoff.Leases)-1]
				switch g.State {
				case ports.HostHandoffClaimed:
					signal.legacySince = record.Unix(lease.ClaimedAt)
				case ports.HostHandoffExpired:
					signal.legacySince = record.Unix(lease.ExpiresAt)
				}
			}
		}
	case "waiting_input":
		facts.Decision, questions, err = openDecision(ctx, tx, id, child.RunID, "", true)
		if err != nil || len(questions) == 0 {
			return signal, err
		}
	case "awaiting_acceptance":
		product = child.Artifact.ProductID // exceptionKey checked the product run.
	}
	signal.body = notice.Parent(code, child.State, child.Task.ChildName, p.Task.ID, id, facts)
	input := []any{p.Task.Owner, strings.ToLower(target), child.State, code, record.Get[*time.Time](node, "state_at"),
		notice.BlockerSignal(code, facts), facts.Decision, questions, product}
	if guidance != nil {
		signal.body += " " + guidance.Description()
		input = append(input, notice.HostCheckSignal(*guidance)...)
	}
	signal.body += p.NoticeHandlingReference(child)
	raw, err := record.JSON(input)
	if err != nil {
		return signal, err
	}
	signal.key = legacy[:strings.LastIndexByte(legacy, ':')] + ":signal:" + string(record.Digest([]byte(raw)))
	return signal, nil
}

// ParentResultCovered uses the retained origin receipt for the final product,
// or the current local acceptance incident for a member of that parent.
func (s LocalOutbox) ParentResultCovered(ctx context.Context, root ports.TaskID, b ports.ExecutionProductBinding, kind ports.BoardNoticeKind, target string) (covered bool, err error) {
	err = s.Parents.read(ctx, func(tx *sql.Tx) error {
		p, err := s.Parents.parent(ctx, tx, root)
		if err != nil {
			return err
		}
		origin := parentNoticeTarget(p)
		if origin == nil || !strings.EqualFold(*origin, target) {
			return nil
		}
		if kind == ports.BoardNoticeCompleted && p.Status == "completed" && p.Final.State == "passed" && memberOutcomeMatches(p.Final, b) {
			noticeID := record.Get[ports.NoticeID](p.State, "notification")
			key := "task-completed:" + string(root) + ":" + string(p.Final.Artifact.Commit)
			return s.Local.read(ctx, func(tasks *sql.Tx) error {
				return tasks.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifications WHERE id=? AND task_id=? AND kind=?
					AND dedupe_key=? AND target_session=? COLLATE NOCASE AND `+originResultRetained+`)`,
					noticeID, b.TaskID, ports.NoticeParent, key, target).Scan(&covered)
			})
		}
		if kind != ports.BoardNoticeAcceptance {
			return nil
		}
		for _, child := range append(p.Children, p.Final) {
			if child.State != "awaiting_acceptance" || child.Approval != nil || !memberOutcomeMatches(child, b) {
				continue
			}
			if p.ParentNoticeRetained(child, ports.NoticeParentInput) {
				covered = true
				return nil
			}
			return s.Local.read(ctx, func(tasks *sql.Tx) error {
				signal, err := s.parentExceptionNotice(ctx, tasks, p, child, ports.NoticeParentInput, target)
				if err != nil || signal.key == "" {
					return err
				}
				return tasks.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifications WHERE task_id=? AND kind=?
					AND target_session=? COLLATE NOCASE AND dedupe_key IN (?,?) AND `+originResultRetained+`)`,
					b.TaskID, ports.NoticeParentInput, target, signal.key, signal.legacy).Scan(&covered)
			})
		}
		return nil
	})
	return covered, err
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
		AND CASE WHEN ? THEN EXISTS(
			SELECT 1 FROM runs r WHERE r.id=t.active_run_id AND r.task_id=t.id AND r.phase='settled')
		ELSE ((status=? AND ?='blocked')
		  OR (status='waiting_input' AND ?='waiting_input' AND EXISTS(
			SELECT 1 FROM questions q WHERE q.task_id=t.id AND q.state='open' AND COALESCE(
				(SELECT e.run_id FROM events e WHERE e.task_id=q.task_id AND e.kind='question_opened'
				 AND json_extract(e.detail_json,'$.request_id')=q.id ORDER BY e.id DESC LIMIT 1),t.active_run_id)=t.active_run_id))
		  OR (?='awaiting_acceptance' AND status IN ('completed','awaiting_acceptance') AND EXISTS(
			SELECT 1 FROM runs r WHERE r.id=t.active_run_id AND r.task_id=t.id AND r.phase='settled' AND r.outcome='completed'))) END`,
		child.Task.ID, *child.RunID, p.ResumeLaunchFailures(child.Task.ChildName, child.RunID) > 0, expected, expected, expected, expected).Scan(&rev)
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
			signal, err := s.parentExceptionNotice(ctx, tasks, p, *child, ports.NoticeParentBlocked, target)
			if err != nil {
				return err
			}
			err = tasks.QueryRowContext(ctx, `SELECT state,error,updated_at FROM notifications
				WHERE task_id=? AND target_session=? COLLATE NOCASE AND
				(dedupe_key=? OR (substr(dedupe_key,1,length(?))=?
					AND substr(dedupe_key,length(?)+1) NOT GLOB '*[^0-9]*'
					AND created_at>=?
					AND (dedupe_key=? OR state IN ('sent','unknown','muted'))))
				ORDER BY CASE WHEN dedupe_key=? THEN 0 ELSE 1 END,created_at DESC LIMIT 1`,
				child.Task.ID, target, signal.key, prefix, prefix, prefix, signal.legacySince, signal.legacy, signal.key).Scan(&out.State, &reason, &at)
			if errors.Is(err, sql.ErrNoRows) {
				if signal.key != "" {
					out.State, out.Reason = ports.NoticePending, "AWAITING_OBSERVER"
				}
				return nil
			}
			if err != nil {
				return err
			}
			out.At = new(record.Time(at))
			out.Reason = interventionError(out.State, reason)
			if signal.key == "" && (out.State == ports.NoticePending || out.State == ports.NoticeClaimed) {
				out.State, out.Reason = ports.NoticeCancelled, "NOTICE_NOT_CURRENT"
			}
			return nil
		})
	})
	return
}
