package application

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// requireActionPolicy consumes an approval only for the exact task operation
// identified by purpose. Questions are durable and remain replayable after a
// process restart. A different product, run, target, or request gets a new
// purpose and cannot reuse the answer.
func (a *Local) requireActionPolicy(ctx context.Context, action ports.PolicyAction, taskID ports.TaskID, purpose string, run *ports.RunID) error {
	if a.ActionPolicy.Decide(action) != ports.PolicyAsk {
		return a.ActionPolicy.Require(action, &taskID)
	}
	qs, err := a.Rows.Questions(ctx, &taskID, nil)
	if err != nil {
		return err
	}
	for _, q := range qs {
		if q.Kind != "action_policy" || q.Reason != "ACTION_POLICY_APPROVAL:"+string(action) || q.PurposeRef == nil || *q.PurposeRef != purpose {
			continue
		}
		if q.State == "answered" && q.Answer != nil {
			answer := strings.ToLower(strings.TrimSpace(*q.Answer))
			if answer == "approve" || answer == "allow" || answer == "yes" {
				return nil
			}
			return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Operator declined "+string(action)+" for this exact operation.")
		}
		return a.ActionPolicy.Require(action, &taskID)
	}
	q := ports.Question{TaskID: taskID, Kind: "action_policy",
		Text:   "Approve the exact " + string(action) + " operation identified by " + purpose + ". Answer approve or decline, then resume the task.",
		Reason: "ACTION_POLICY_APPROVAL:" + string(action), PurposeRef: &purpose, RunID: run}
	if _, err := a.Control.OpenQuestion(ctx, q, nil); err != nil {
		return err
	}
	return a.ActionPolicy.Require(action, &taskID)
}
