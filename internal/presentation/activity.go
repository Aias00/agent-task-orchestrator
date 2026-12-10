package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/parentactivity"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ActivityPage binds live evidence to the same status and run as other task views.
func ActivityPage(view ports.StatusView, now time.Time) ports.ActivityPage {
	page := ports.ActivityPage{Events: []ports.ActivityEvent{}}
	if view.Activity != nil {
		page = *view.Activity
	}
	s := &page.Summary
	s.Status = legacyStatus(view, boolField(view.Document, "legacy_advisory_completion"))
	if s.ReviewTrend == nil {
		s.ReviewTrend = []ports.ReviewRound{}
	}
	if view.Run != nil {
		r := view.Run
		s.Run = r.Binding.RunID
		stage := parentactivity.ReadStage(r.Stage, s.Run)
		if stage.ID != "" {
			if step := stage.CurrentStep(); step != "" || stage.ID != s.Stage {
				s.Step = step
			}
			s.Stage, s.Attempt = stage.ID, stage.Attempt
		}
		if s.Attempt == 0 {
			s.Attempt = r.Binding.Attempt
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
	}
	if at := view.Execution.At; at != nil && (view.Execution.Source == "local_task" || view.Execution.Source == "node_read") && (s.LastEventAt == nil || at.After(*s.LastEventAt)) {
		s.LastEventAt = at
	}
	if s.LastEventAt != nil {
		idle := max(0, int64(now.Sub(*s.LastEventAt).Seconds()))
		s.IdleSeconds = &idle
	}
	if view.Activity == nil {
		for _, c := range view.Criteria {
			if c.Criterion.Kind == ports.CommandCriterion {
				s.ChecksTotal++
				if c.State == "passed" {
					s.ChecksPassed++
				}
			}
		}
	}
	if r := view.Review; r != nil && r.Result.Verdict != nil && r.Binding.Run.RunID == s.Run && len(s.ReviewTrend) == 0 {
		v := r.Result.Verdict
		s.ReviewTrend = []ports.ReviewRound{{Round: r.Binding.Round, Verdict: v.Verdict, FindingCount: len(v.Findings)}}
	}
	return page
}
