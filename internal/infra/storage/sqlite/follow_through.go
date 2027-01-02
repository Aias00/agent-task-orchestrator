package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const followThroughEvent = "notice_follow_through"

const localFollowThroughPrefix = "follow-through:"
const localFailureFollowThroughPrefix = localFollowThroughPrefix + "failure:"

func standaloneFollowThrough(t taskRow) bool {
	return !t.Stop && t.Summary.Task.Kind == ports.StandaloneTask && t.Origin.Kind != "cluster" &&
		t.Origin.Kind != "cluster_host_git" && t.Origin.Kind != "workflow"
}

func localFollowThroughKeyPrefix(t taskRow, f ports.NoticeFollowThrough) string {
	if (t.Summary.State == "blocked" || t.Summary.State == "failed") && f.Reason != "ANSWER_RECORDED" {
		return localFailureFollowThroughPrefix
	}
	return localFollowThroughPrefix
}

func (s *Local) followThrough(ctx context.Context, tx *sql.Tx, t taskRow, now time.Time) (*ports.NoticeFollowThrough, error) {
	return s.followThroughForNotice(ctx, tx, t, now, "")
}

// An initial alert must be the actual delivery selected for this occurrence.
// A matching task alone could identify a replacement run or a later incident.
func (s *Local) followThroughForNotice(ctx context.Context, tx *sql.Tx, t taskRow, now time.Time, initial ports.NoticeID) (*ports.NoticeFollowThrough, error) {
	if !standaloneFollowThrough(t) {
		return nil, nil
	}
	id := t.Summary.Task.ID
	f := ports.NoticeFollowThrough{ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: t.active},
		Current: true, State: ports.FollowPending, Responsible: ports.ResponsibleController}
	if t.Summary.Blocker != nil && noticeReason.MatchString(string(*t.Summary.Blocker)) {
		f.Reason = *t.Summary.Blocker
	}
	var run ports.RunRecord
	if t.active != nil {
		var err error
		run, err = scanRun(tx.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE id=? AND task_id=?", *t.active, id), t)
		if err != nil {
			return nil, err
		}
		f.Recovery = notice.TransportRecovery(&run)
		f.Since = run.FinishedAt
	}
	var incident string
	var signal ports.SHA256
	var responsibility []any
	switch t.Summary.State {
	case "blocked", "failed", "waiting_input", "awaiting_acceptance", "unknown", "completed":
		manual, err := s.manualDecisionPending(ctx, tx, t)
		if err != nil {
			return nil, err
		}
		if t.Summary.State == "completed" && !manual {
			return nil, nil
		}
		kind := ""
		if f.Reason == "REVIEW_CHANGES_REQUESTED" {
			kind = ports.ReviewBudgetQuestion
		}
		d, err := followThroughDecision(ctx, tx, id, t.active, kind, kind == "")
		if err != nil {
			return nil, err
		}
		var product ports.ProductID
		switch {
		case manual:
			f.State, f.Responsible, f.Reason = ports.FollowWaiting, ports.ResponsibleHuman, "MANUAL_REQUIRED"
			product = t.Product.ID
		case len(d.Questions) > 0:
			f.State, f.Responsible = ports.FollowWaiting, ports.ResponsibleHuman
		case d.Answer != "" && run.State == ports.RunSettled &&
			(t.Summary.State == "waiting_input" || f.Reason == "REVIEW_CHANGES_REQUESTED"):
			f.Reason, f.Since = "ANSWER_RECORDED", d.AnsweredAt
		case t.Summary.State == "waiting_input" || t.Summary.State == "awaiting_acceptance":
			f.Responsible = ports.ResponsibleNone
		case t.active != nil && f.Reason == ports.ErrHostCheckHandoffPending:
			handoff, err := s.hostCheckLedger(ctx, tx, t, 0)
			if err != nil {
				return nil, err
			}
			g := task.HostCheckTaskGuidance(handoff.HostCheckHandoff, t.TaskRecord, t.active)
			if g.BindsRun(t.active) {
				responsibility = notice.HostCheckSignal(g.At(now))
			}
			if active := record.HostCheckFollowThrough(g, t.active, now); active != nil {
				f.State, f.Responsible, f.ProgressAt = ports.FollowRecovering, ports.ResponsibleExecutionHost, active.ProgressAt
			}
		case t.active != nil && f.Reason == ports.ErrProviderQuota:
			q, err := s.quotaEvidence(ctx, tx, t, *t.active)
			if err != nil {
				return nil, err
			}
			if q != nil {
				responsibility = []any{q.status.Evidence, q.status.Authorization}
				if state := q.recovery(t, now); state == "waiting" || state == "due" {
					f.State, f.Responsible = ports.FollowRecovering, ports.ResponsibleExecutionHost
					f.Recovery = &ports.NoticeRecovery{State: "quota_" + state, Reason: f.Reason, Next: q.status.EarliestResume}
				}
			}
		}
		facts := notice.RunFacts(&run, t.Summary.Blocker)
		signal = notice.BlockerSignal(f.Reason, facts)
		decision, _ := json.Marshal([]any{d.Topic, d.Questions, d.Answer, product, f.Responsible, responsibility})
		incident = string(record.Digest(decision))
	case "running":
		if f.Recovery != nil && (f.Recovery.State == "scheduled" || f.Recovery.State == "retrying") {
			f.State, f.Responsible, f.Reason = ports.FollowRecovering, ports.ResponsibleExecutionHost, f.Recovery.Reason
			incident = "transport"
		}
	default:
		return nil, nil
	}
	intervention, selected, err := readInterventionReceipt(ctx, tx, t, nil, now)
	if err != nil || initial != "" && (selected != initial || f.Reason == "ANSWER_RECORDED") {
		return nil, err
	}
	if intervention != nil && len(intervention.Deliveries) != 0 && f.Reason != "ANSWER_RECORDED" {
		f.Delivery = &intervention.Deliveries[0]
		if t.Summary.State == "running" {
			f.State, f.Responsible = ports.FollowPending, ports.ResponsibleController
			incident, f.Reason, f.WatchdogAlert = intervention.Occurrence, intervention.Reason, intervention.Occurrence
			var first float64
			if err := tx.QueryRowContext(ctx, "SELECT first_seen FROM watchdog_alerts WHERE id=? AND task_id=?", incident, id).Scan(&first); err != nil {
				return nil, err
			}
			f.Since = new(record.Time(first))
		}
	}
	if incident == "" {
		return nil, nil
	}
	if f.Since == nil && t.Summary.State != "running" {
		f.Since = t.times.UpdatedAt
	}
	if err := bindFollowThrough(ctx, tx, t, &f, signal, incident); err != nil {
		return nil, err
	}
	phase := record.FollowThroughPhase(f)
	if phase == "" {
		return &f, nil
	}
	group := localFollowThroughKeyPrefix(t, f) + f.ID + ":" + phase
	var created, updated float64
	var reminder ports.Notification
	err = tx.QueryRowContext(ctx, `SELECT state,receipt_id,created_at,updated_at,error FROM notifications
		WHERE task_id=? AND (dedupe_key=? OR dedupe_key LIKE ?) AND state<>'cancelled'
		ORDER BY CASE WHEN state IN ('sent','unknown') THEN 0 ELSE 1 END,created_at DESC LIMIT 1`, id, group, group+":%").
		Scan(&reminder.State, &reminder.ReceiptID, &created, &updated, &reminder.Reason)
	if err == nil {
		reminder.CreatedAt, reminder.UpdatedAt = record.Time(created), record.Time(updated)
		if record.FollowThroughReminderCovers(reminder, f) {
			delivery := record.NoticeDelivery(reminder, "origin_codex")
			f.Reminder = &delivery
		}
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	return &f, nil
}

func bindFollowThrough(ctx context.Context, tx *sql.Tx, t taskRow, f *ports.NoticeFollowThrough, signal ports.SHA256, incident string) error {
	raw, _ := json.Marshal([]any{f.TaskID, t.active, t.Origin.Kind, t.Origin.SessionID, t.Summary.State, f.Since, f.Reason, signal, incident})
	f.ID = string(record.Digest(raw))
	var stored string
	err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id IS ? AND kind=?
		AND json_extract(detail_json,'$.occurrence_id')=? ORDER BY id DESC LIMIT 1`, f.TaskID, t.active, followThroughEvent, f.ID).Scan(&stored)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	receipt, err := record.Decode[ports.NoticeFollowThrough](stored)
	if err != nil {
		return err
	}
	record.ApplyFollowThroughReceipt(f, receipt)
	return nil
}

func (s *Local) ReadNoticeFollowThrough(ctx context.Context, expected ports.TaskRecord, active *ports.RunID) (out []ports.NoticeFollowThrough, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, expected.Summary.Task.ID)
		if err != nil || t.Revision != expected.Revision || !record.Equal(t.active, active) {
			return err
		}
		f, err := s.followThrough(ctx, tx, t, time.Now().UTC())
		if err != nil {
			return err
		}
		if f != nil {
			out = append(out, *f)
		}
		rows, err := noticeFollowThroughReceipts(ctx, tx, t.Summary.Task.ID)
		if err != nil {
			return err
		}
		for _, receipt := range rows {
			if f != nil && receipt.ID == f.ID {
				continue
			}
			receipt.Current, receipt.Responsible = false, ports.ResponsibleNone
			if receipt.Resolution == nil {
				receipt.State = ports.FollowSuperseded
				resolved, err := followThroughWatchdogResolved(ctx, tx, receipt)
				if err != nil {
					return err
				}
				if resolved {
					receipt.State = ports.FollowResolved
				}
			}
			out = append(out, receipt)
		}
		return nil
	})
	return
}

func noticeFollowThroughReceipts(ctx context.Context, tx *sql.Tx, id ports.TaskID) ([]ports.NoticeFollowThrough, error) {
	return readRows(ctx, tx, func(row scanner) (ports.NoticeFollowThrough, error) {
		var raw string
		if err := row.Scan(&raw); err != nil {
			return ports.NoticeFollowThrough{}, err
		}
		return record.Decode[ports.NoticeFollowThrough](raw)
	}, `SELECT detail_json FROM events WHERE id IN (
		SELECT max(id) FROM events WHERE task_id=? AND kind=? GROUP BY json_extract(detail_json,'$.occurrence_id'))
		ORDER BY id DESC`, id, followThroughEvent)
}

func followThroughWatchdogResolved(ctx context.Context, tx *sql.Tx, f ports.NoticeFollowThrough) (bool, error) {
	if f.WatchdogAlert == "" || f.RunID == nil {
		return false, nil
	}
	var resolved bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchdog_alerts
		WHERE id=? AND task_id=? AND run_id=? AND state='resolved' AND resolved_at IS NOT NULL)`,
		f.WatchdogAlert, f.TaskID, f.RunID).Scan(&resolved)
	return resolved, err
}

// Persist the first applicable product in the completion or acceptance
// transaction so a later verification run cannot change its attribution.
func (s *Local) resolveNoticeFollowThrough(ctx context.Context, tx *sql.Tx, id ports.TaskID) error {
	t, err := s.task(ctx, tx, id)
	if err != nil || !standaloneFollowThrough(t) || !resultReady(t) || t.Product == nil ||
		task.ManualActionPending(t.TaskRecord) || task.ManualDecisionPending(t.TaskRecord, *t.active) {
		return err
	}
	current, err := s.standaloneDecisionCurrent(ctx, tx, t)
	if err != nil || !current {
		return err
	}
	rows, err := noticeFollowThroughReceipts(ctx, tx, id)
	if err != nil {
		return err
	}
	for _, f := range rows {
		if f.Resolution != nil {
			continue
		}
		resolved, err := followThroughWatchdogResolved(ctx, tx, f)
		if err != nil {
			return err
		}
		if resolved {
			continue
		}
		f.State, f.Current, f.Responsible = ports.FollowResolved, false, ports.ResponsibleNone
		f.Resolution = &ports.ExecutionProductBinding{
			ExecutionBinding: ports.ExecutionBinding{TaskID: id, RunID: t.active}, ProductID: t.Product.ID,
		}
		if _, err := s.event(ctx, tx, id, f.RunID, followThroughEvent, f); err != nil {
			return err
		}
	}
	return nil
}

func (s *Local) AcknowledgeNoticeFollowThrough(ctx context.Context, actor ports.PrincipalID, req ports.ReceiptAckRequest) (out ports.ConsumerPosition, err error) {
	if actor != "@local" {
		return out, record.Error(ports.ErrForbidden)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, req.ParentID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		f, err := s.followThrough(ctx, tx, t, now)
		if err != nil {
			return err
		}
		if f == nil {
			return record.Error(ports.ErrStaleRequest)
		}
		changed, err := record.AdvanceFollowThrough(f, *req.FollowThrough, now)
		if err != nil {
			return err
		}
		out = ports.ConsumerPosition{ParentID: req.ParentID, Principal: actor, FollowThrough: f}
		if changed {
			_, err = s.event(ctx, tx, f.TaskID, f.RunID, followThroughEvent, f)
		}
		return err
	})
	return
}

func (s *Local) SampleNoticeFollowThrough(ctx context.Context, expected ports.TaskRecord, now time.Time, policy ports.NotificationPolicy) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, expected.Summary.Task.ID)
		if err != nil || t.Revision != expected.Revision || t.Origin.Kind != "codex" || t.Origin.SessionID == nil ||
			!queueUUID.MatchString(*t.Origin.SessionID) {
			return err
		}
		f, err := s.followThrough(ctx, tx, t, now)
		if err != nil || f == nil {
			return err
		}
		phase := record.FollowThroughReminder(*f, now, policy.StallInterval)
		if phase == "" || f.Reminder != nil {
			return nil
		}
		if f.Reason == ports.WatchdogStalled && (policy.Mode == ports.NotificationQuiet || policy.ModeSource == ports.NotificationLegacyDefault) {
			return nil
		}
		return insertNotice(ctx, tx, ports.Notification{TaskID: f.TaskID, Target: t.Origin.SessionID,
			Kind: ports.NoticeFollowUp, DedupeKey: record.FollowThroughKey(localFollowThroughKeyPrefix(t, *f), *f, phase), Body: record.FollowThroughMessage(*f, phase)})
	})
}

// An active alert can outlive a sample's stall window. Reconstruct its exact
// receipt and phase only to defer an existing claim, never to authorize a send.
func retainedStall(ctx context.Context, tx *sql.Tx, t taskRow) (*ports.NoticeFollowThrough, error) {
	f := ports.NoticeFollowThrough{ExecutionBinding: ports.ExecutionBinding{TaskID: t.Summary.Task.ID, RunID: t.active},
		Current: true, State: ports.FollowPending, Responsible: ports.ResponsibleController, Reason: ports.WatchdogStalled}
	var first float64
	err := tx.QueryRowContext(ctx, `SELECT id,first_seen FROM watchdog_alerts
		WHERE task_id=? AND run_id=? AND code=? AND state='active' ORDER BY last_seen DESC LIMIT 1`,
		f.TaskID, t.active, f.Reason).Scan(&f.WatchdogAlert, &first)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.Since = new(record.Time(first))
	return &f, bindFollowThrough(ctx, tx, t, &f, "", f.WatchdogAlert)
}

func (s *Local) followThroughCurrent(ctx context.Context, tx *sql.Tx, n *noticeRow, now time.Time, claim ports.NoticeClaim) (current, due bool, err error) {
	t, err := s.task(ctx, tx, n.TaskID)
	if err != nil {
		return false, false, err
	}
	f, err := s.followThrough(ctx, tx, t, now)
	retained := err == nil && standaloneFollowThrough(t) && t.Summary.State == "running" && (f == nil || f.WatchdogAlert == "")
	if retained {
		f, err = retainedStall(ctx, tx, t)
	}
	if err != nil || f == nil || f.ProgressAt != nil && f.ProgressAt.After(n.CreatedAt) {
		return false, false, err
	}
	if f.Reason == ports.WatchdogStalled && (claim.ProgressModeSource == ports.NotificationLegacyDefault || claim.Mode == ports.NotificationQuiet) {
		return false, false, nil
	}
	phase := record.FollowThroughPhase(*f)
	current = phase != "" && n.DedupeKey == record.FollowThroughKey(localFollowThroughKeyPrefix(t, *f), *f, phase)
	if !current || retained {
		return current, false, nil
	}
	interval := claim.StallInterval
	if interval == 0 && claim.Mode == "" {
		interval = time.Nanosecond
	}
	due = record.FollowThroughReminder(*f, now, interval) == phase
	if due && claim.ControllerWakeup {
		n.delivery.Wakeup = record.ControllerWakeup(*f, n.Kind)
	}
	return true, due, nil
}
