package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type ActionItemTask struct {
	Task    ports.TaskBinding
	Origin  string
	Manual  bool
	Unknown bool
	Follow  *ports.NoticeFollowThrough
	ports.ActionObservation
}

// PendingManualDecision reads the product and its decision run in one snapshot.
// A brief candidate also pins the run it discovered before authorization.
func (s *Local) PendingManualDecision(ctx context.Context, id ports.TaskID, run *ports.RunID) (pending bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil || run != nil && !record.Equal(t.active, run) {
			return err
		}
		pending, err = s.manualDecisionPending(ctx, tx, t)
		return err
	})
	return
}

func (s *Local) manualDecisionPending(ctx context.Context, tx *sql.Tx, t taskRow) (bool, error) {
	if t.active == nil || t.Product == nil || !contract.ValidProduct(t.Product.ID) || !task.ManualDecisionPending(t.TaskRecord, *t.active) {
		return false, nil
	}
	return s.standaloneDecisionCurrent(ctx, tx, t)
}

// ActionItemTasks reads task, question and recovery facts in one short snapshot.
func (s *Local) ActionItemTasks(ctx context.Context) (rows []ActionItemTask, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		tasks, err := readRows(ctx, tx, s.scanTask, "SELECT "+taskColumns+`
			FROM tasks WHERE status IN ('blocked','failed','waiting_input','awaiting_acceptance','unknown','dispatch_unknown')
			OR status='running' AND EXISTS(SELECT 1 FROM watchdog_alerts WHERE task_id=tasks.id AND state='active' AND code='EXECUTION_STALLED')
			OR status='completed' AND product_json IS NOT NULL
			OR status NOT IN ('completed','stopped') AND reason IN ('EXECUTION_UNKNOWN','INPUT_DELIVERY_UNKNOWN','DISPATCH_UNKNOWN')
			OR status NOT IN ('completed','stopped') AND EXISTS(SELECT 1 FROM questions WHERE task_id=tasks.id AND state='open')`)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			if t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git" || t.Origin.Kind == "cluster_workflow" {
				continue
			}
			binding, err := watchdogBinding(ctx, tx, t)
			if err != nil {
				return err
			}
			id := binding.ID
			obs := ports.ActionObservation{RunID: t.active, Generation: binding.Generation, ObservedAt: &t.Summary.Updated, SourceSeq: &t.Revision}
			if !t.Stop && t.Summary.State != "completed" {
				questions, err := readRows(ctx, tx, scanQuestion, "SELECT "+questionFields+
					" FROM questions WHERE task_id=? AND state='open' ORDER BY id", id)
				if err != nil {
					return err
				}
				for _, q := range questions {
					if !record.Equal(q.RunID, t.active) {
						continue
					}
					if q.Kind == ports.ReviewBudgetQuestion {
						obs.ReviewBudgetID = q.ID
					}
					task.ObserveActionQuestion(&obs, q.ID, q.Occurrence, id, id)
				}
			}
			manual, err := s.manualDecisionPending(ctx, tx, t)
			if err != nil {
				return err
			}
			if manual {
				obs.ProductID, obs.InputSHA = t.Product.ID, t.Product.InputSHA256
				obs.Acceptance = task.ProductDecision(t.TaskRecord, t.active)
			}
			unknown := task.UnknownActionState(string(t.Summary.State), t.Summary.Blocker)
			if unknown && t.active != nil {
				proof, _, _, err := s.recoverable(ctx, tx, id, *t.active)
				if err != nil && !record.Is(err, ports.ErrInputDeliveryUnknown) {
					return err
				}
				if proof != nil {
					obs.RecoveryEvent = proof.Event
				}
			}
			var follow *ports.NoticeFollowThrough
			if binding.Kind == ports.StandaloneTask && len(obs.Questions) == 0 && !manual {
				follow, err = s.followThrough(ctx, tx, t, time.Now().UTC())
				if err != nil {
					return err
				}
			}
			if follow != nil || len(obs.Questions) != 0 || manual || unknown || t.Origin.Kind == "child_task" && t.Summary.State == "waiting_input" {
				rows = append(rows, ActionItemTask{Task: binding, Origin: t.Origin.Kind, Manual: manual, Unknown: unknown, Follow: follow, ActionObservation: obs})
			}
		}
		return nil
	})
	return
}
