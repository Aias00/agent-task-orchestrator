package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ActivityPage binds live evidence to the same status and run as other task views.
func ActivityPage(view ports.StatusView, now time.Time) ports.ActivityPage {
	page := ports.ActivityPage{Events: []ports.ActivityEvent{}}
	bound := view.Execution.Current && statusRunMatches(view)
	usePage := bound && view.Activity != nil && (view.Activity.Summary.Run == "" || view.Activity.Summary.Run == view.Run.Binding.RunID)
	if usePage {
		page = *view.Activity
	}
	s := &page.Summary
	s.Status = displayStatus(view)
	if s.ReviewTrend == nil {
		s.ReviewTrend = []ports.ReviewRound{}
	}
	if bound {
		r := view.Run
		s.Run = r.Binding.RunID
		stage := parentactivity.ReadStage(r.Stage, s.Run)
		if stage.ID != "" && (r.Binding.Attempt == 0 || stage.Attempt == r.Binding.Attempt) {
			if stage.Attempt != s.Attempt || stage.ID != s.Stage || stage.CurrentStep() == "" {
				// The event page can straddle a retry or a step transition.
				// Keep the timeline, but retire the earlier live action.
				s.CurrentAction, s.Step = "", ""
			}
			if step := stage.CurrentStep(); step != "" {
				s.Step = step
			}
			s.Stage, s.Attempt = stage.ID, stage.Attempt
		} else if r.Binding.Attempt > 0 && s.Attempt != r.Binding.Attempt {
			s.Stage, s.Step, s.CurrentAction, s.Attempt = "", "", "", r.Binding.Attempt
		}
		if r.StartedAt != nil {
			end := now
			if r.FinishedAt != nil {
				end = *r.FinishedAt
			}
			s.ElapsedSeconds = max(0, int64(end.Sub(*r.StartedAt).Seconds()))
		}
		if r.Stop && r.State == ports.RunSettled {
			s.Status = "stopped"
		}
		start := r.StartedAt
		if s.LastEventAt != nil && (s.LastEventAt.After(now) || start != nil && s.LastEventAt.Before(*start)) {
			s.LastEventAt, s.IdleSeconds = nil, nil
		}
		if at := view.Execution.At; at != nil && (view.Execution.Source == "local_task" || view.Execution.Source == "node_read") &&
			(start == nil || !at.Before(*start)) && !at.After(now) && (s.LastEventAt == nil || at.After(*s.LastEventAt)) {
			s.LastEventAt = at
		}
	}
	if s.LastEventAt != nil {
		idle := max(0, int64(now.Sub(*s.LastEventAt).Seconds()))
		s.IdleSeconds = &idle
	}
	if view.Run == nil && view.Activity != nil && view.Activity.Summary.Run == "" && view.Activity.Summary.ChecksTotal > 0 {
		// Before dispatch the host can already count frozen commands.
		s.ChecksTotal = view.Activity.Summary.ChecksTotal
	} else if !usePage {
		for _, c := range view.Criteria {
			if c.Criterion.Kind == ports.CommandCriterion {
				s.ChecksTotal++
				if c.State == "passed" && bound && currentCheck(c.Source, &view, s) {
					s.ChecksPassed++
				}
			}
		}
	}
	if r := view.Review; bound && r != nil && r.Result.Verdict != nil && r.Binding.Run.RunID == s.Run &&
		r.Binding.Run.Task.ID == view.Task.Task.ID && sameGeneration(r.Binding.Run.Task.Generation, view.Task.Task.Generation) &&
		(r.Binding.Run.Attempt == 0 || s.Attempt == 0 || r.Binding.Run.Attempt == s.Attempt) && len(s.ReviewTrend) == 0 {
		v := r.Result.Verdict
		s.ReviewTrend = []ports.ReviewRound{{Round: r.Binding.Round, Verdict: v.Verdict, FindingCount: len(v.Findings)}}
	}
	return page
}

func currentCheck(ref *ports.ProofRef, view *ports.StatusView, s *ports.LiveActivitySummary) bool {
	if ref == nil || ref.Source != ports.ProofHostCheck || s.Run == "" {
		return false
	}
	task := view.Task.Task
	b := ref.Binding
	// A bound node read translates the run to the public task ID but
	// retains the host receipt under the placement's local ID.
	if b.TaskID != task.ID && (view.Execution.Source != "node_read" || task.LocalTaskID == nil ||
		*task.LocalTaskID == "" || b.TaskID != *task.LocalTaskID || !ports.Equal(task.LocalTaskID, view.Run.Binding.Task.LocalTaskID)) {
		return false
	}
	return b.RunID != nil && *b.RunID == s.Run && sameGeneration(b.Generation, task.Generation) &&
		(b.Attempt == nil || s.Attempt == 0 || *b.Attempt == s.Attempt)
}
