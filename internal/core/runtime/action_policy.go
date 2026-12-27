package runtime

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// policyPurpose is the immutable witness for one host operation. It includes
// the frozen task and the exact candidate inputs so an answer cannot cross a
// retry, product, publication target, or task boundary.
func policyPurpose(action ports.PolicyAction, task ports.TaskRecord, binding ports.RunBinding, values ...any) (string, error) {
	hash, err := contract.Digest([]any{string(action), task.Summary.Task.ID, task.Summary.Task.Owner, task.Spec.Digest,
		binding.RunID, binding.Attempt,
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
	purposeBinding := binding
	if action == ports.PolicyGitPublication && task.Product != nil && task.Product.ProducingRun != "" {
		// Host finalization retries use fresh short-lived runs. The approval
		// must remain bound to the immutable product-producing run so an
		// operator does not have to approve the same sealed publication again
		// merely because finalization was retried.
		purposeBinding.RunID = task.Product.ProducingRun
		purposeBinding.Attempt = task.Product.ProducingAttempt
	}
	purpose, err := policyPurpose(action, task, purposeBinding, values...)
	if err != nil {
		return err
	}
	qs, err := e.Rows.Questions(ctx, &task.Summary.Task.ID, nil)
	if err != nil {
		return err
	}
	for _, q := range qs {
		if q.Kind != "action_policy" || q.Reason != "ACTION_POLICY_APPROVAL:"+string(action) || q.PurposeRef == nil || *q.PurposeRef != purpose ||
			q.RunID == nil || action != ports.PolicyGitPublication && *q.RunID != binding.RunID {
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
