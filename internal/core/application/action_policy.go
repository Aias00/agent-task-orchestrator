package application

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func policyQuestionDecision(questions []ports.Question, action ports.PolicyAction, run *ports.RunID) (found, approved bool) {
	for _, q := range questions {
		if q.Kind != "action_policy" || q.Reason != "ACTION_POLICY_APPROVAL:"+string(action) || q.State != "answered" || q.Answer == nil ||
			run == nil || q.RunID == nil || *q.RunID != *run {
			continue
		}
		answer := strings.ToLower(strings.TrimSpace(*q.Answer))
		return true, answer == "approve" || answer == "allow" || answer == "yes"
	}
	return false, false
}

// taskAdmissionDecision returns the answer and the planned run reserved by the
// admission question. A task admission question is opened before a run exists,
// so its run ID is carried by the question event until the approved submission
// prepares that run.
func taskAdmissionDecision(task ports.TaskRecord, questions []ports.Question) (found, approved bool, run *ports.RunID) {
	for _, q := range questions {
		if q.Kind != "action_policy" || q.Reason != "ACTION_POLICY_APPROVAL:"+string(ports.PolicyTaskAdmission) ||
			q.State != "answered" || q.Answer == nil || q.RunID == nil || q.PurposeRef == nil {
			continue
		}
		purpose, err := admissionPolicyPurpose(task, *q.RunID)
		if err != nil || *q.PurposeRef != purpose {
			continue
		}
		answer := strings.ToLower(strings.TrimSpace(*q.Answer))
		return true, answer == "approve" || answer == "allow" || answer == "yes", q.RunID
	}
	return false, false, nil
}

func admissionPolicyPurpose(task ports.TaskRecord, run ports.RunID) (string, error) {
	hash, err := contract.Digest([]any{string(ports.PolicyTaskAdmission), task.Summary.Task.ID, task.Summary.Task.Owner, task.Spec.Digest, run})
	return string(hash), err
}

func (a *Local) requirePublicationPolicy(ctx context.Context, task ports.TaskRecord, req ports.LandRequest) error {
	if task.Product == nil {
		return nil
	}
	purpose := string(task.Product.ID) + ":" + string(task.Spec.Digest)
	if req.Push {
		purpose += ":push"
	} else {
		purpose += ":local"
	}
	if req.ForceReview {
		purpose += ":force-review"
	}
	if task.HostGit != nil {
		purpose += ":" + string(task.HostGit.Candidate.Commit) + ":" + task.HostGit.Candidate.Ref
	}
	return a.requireActionPolicy(ctx, ports.PolicyGitPublication, task.Summary.Task.ID, purpose, &task.Product.Run.RunID)
}

func (a *Local) holdTaskAdmission(ctx context.Context, task ports.TaskRecord, run ports.RunID) error {
	purpose, err := admissionPolicyPurpose(task, run)
	if err != nil {
		return err
	}
	questions, err := a.Rows.Questions(ctx, &task.Summary.Task.ID, nil)
	if err != nil {
		return err
	}
	for _, q := range questions {
		if q.Kind == "action_policy" && q.Reason == "ACTION_POLICY_APPROVAL:"+string(ports.PolicyTaskAdmission) && q.PurposeRef != nil && *q.PurposeRef == purpose {
			return nil
		}
	}
	_, err = a.Control.OpenQuestion(ctx, ports.Question{TaskID: task.Summary.Task.ID, RunID: &run, Kind: "action_policy",
		Text:   "Approve the exact task_admission operation. Answer approve or decline, then resume the task.",
		Reason: "ACTION_POLICY_APPROVAL:" + string(ports.PolicyTaskAdmission), PurposeRef: &purpose}, nil)
	return err
}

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
