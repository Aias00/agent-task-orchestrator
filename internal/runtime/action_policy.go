package runtime

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// policyPurpose is the immutable witness for one host operation. It includes
// the frozen task and the exact candidate inputs so an answer cannot cross a
// retry, product, publication target, or task boundary.
func policyPurpose(action ports.PolicyAction, task ports.TaskRecord, binding ports.RunBinding, values ...any) (string, error) {
	hash, err := contract.Digest([]any{string(action), task.Summary.Task.ID, task.Summary.Task.Owner, task.Spec.Digest,
		binding.Task.Generation, binding.Task.ControlEpoch, values})
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func (e *Executor) requirePolicy(ctx context.Context, action ports.PolicyAction, task ports.TaskRecord, binding ports.RunBinding, values ...any) error {
	if e.ActionPolicy.Decide(action) != ports.PolicyAsk {
		return e.ActionPolicy.Require(action, &task.Summary.Task.ID)
	}
	purpose, err := policyPurpose(action, task, binding, values...)
	if err != nil {
		return err
	}
	qs, err := e.Rows.Questions(ctx, &task.Summary.Task.ID, nil)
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
			return contract.ErrorDetail(ports.ErrForbidden, &task.Summary.Task.ID, "Operator declined "+string(action)+" for this exact operation.")
		}
		return e.ActionPolicy.Require(action, &task.Summary.Task.ID)
	}
	if e.Control == nil {
		return e.ActionPolicy.Require(action, &task.Summary.Task.ID)
	}
	text := "Approve the exact " + string(action) + " operation. Answer approve or decline, then resume the task."
	_, err = e.Control.OpenQuestion(ctx, ports.Question{TaskID: task.Summary.Task.ID, RunID: &binding.RunID,
		Kind: "action_policy", Text: text, Reason: "ACTION_POLICY_APPROVAL:" + string(action), PurposeRef: &purpose}, nil)
	if err != nil {
		return err
	}
	return e.ActionPolicy.Require(action, &task.Summary.Task.ID)
}
