package parent

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func withActionItems(report ports.ChildReport, status ports.StatusView) (ports.ChildReport, error) {
	var fields struct {
		Pending []struct {
			Kind       string                    `json:"kind"`
			ID         ports.RequestID           `json:"request_id"`
			Occurrence *ports.DecisionOccurrence `json:"occurrence"`
		} `json:"pending"`
	}
	_ = json.Unmarshal(status.Document, &fields)
	run := report.Run.Binding
	o := ports.ActionObservation{RunID: &run.RunID, Generation: run.Task.Generation}
	for _, q := range fields.Pending {
		if q.Kind == ports.ReviewBudgetQuestion {
			o.ReviewBudgetID = q.ID
		}
		task.ObserveActionQuestion(&o, q.ID, q.Occurrence, run.Task.ID, run.Task.ID)
	}
	if report.State == "unknown" || task.UnknownActionState(string(status.Task.State), status.Task.Blocker) {
		o.RecoveryEvent = task.ActionRecoveryEvent(status.Document, o.RunID)
	}
	doc := reportFields(report)
	if err := doc.Set("action_items", o); err != nil {
		return report, err
	}
	var err error
	report.Document, err = contract.Encode(doc)
	return report, err
}

func saveActionObservation(n record.Object, ch ports.ChildSnapshot, r ports.ChildReport) {
	o := record.Get[ports.ActionObservation](reportFields(r), "action_items")
	if o.RunID == nil || *o.RunID != r.Run.Binding.RunID || o.Generation == nil || *o.Generation != ch.Generation {
		return
	}
	slices.Sort(o.Questions)
	if len(o.Questions) == 0 && r.Product == nil && !task.UnknownActionState(r.State, r.Run.Reason) {
		delete(n, "action_items")
		return
	}
	prior := record.Get[ports.ActionObservation](n, "action_items")
	now := time.Now().UTC()
	// Refresh a continuing observation without writing on every scheduler tick.
	if prior.ObservedAt != nil && now.Sub(*prior.ObservedAt) < task.ActionObservationTTL/3 &&
		ports.Equal(prior.RunID, o.RunID) && ports.Equal(prior.Generation, o.Generation) &&
		ports.Equal(prior.RecoveryEvent, o.RecoveryEvent) && slices.Equal(prior.Questions, o.Questions) &&
		maps.EqualFunc(prior.QuestionOccurrences, o.QuestionOccurrences, func(a, b ports.DecisionOccurrence) bool { return a.ID == b.ID }) {
		return
	}
	o.ObservedAt = &now
	_ = n.Set("action_items", o)
}
