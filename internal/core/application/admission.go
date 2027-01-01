package application

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func (a *Local) Submit(ctx context.Context, c ports.Caller, req ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	var out ports.SubmissionReceipt
	call, cancel := context.WithTimeout(ctx, placementTimeout)
	defer cancel()
	if err := a.retryAccess(c, req.RetryFrom); err != nil {
		return out, err
	}
	if req.Foreground && !trustedLocal(c) {
		return out, api(ports.ErrForbidden)
	}
	if req.After != "" {
		if !trustedLocal(c) || a.NodeStore && a.ControllerSubmit == nil {
			return out, api(ports.ErrForbidden)
		}
		if req.Foreground || req.RetryFrom != nil || !contract.ValidID(string(req.After), "task") {
			return out, api(ports.ErrUsage)
		}
		if a.FollowupVersion == "" {
			return out, api(ports.ErrUnsupportedCapability)
		}
	}
	parent, err := contract.IsParentSpec(req.RawSpec)
	if err != nil {
		return out, err
	}
	if c.Authority == ports.ClusterAuthority {
		if a.Cluster == nil {
			return out, api(ports.ErrClusterTaskConfigRequired)
		}
		return a.Cluster.Submit(ctx, c, req)
	}
	if a.ControllerSubmit != nil {
		return a.ControllerSubmit(ctx, c, req)
	}
	if parent {
		if req.After != "" || req.RetryFrom != nil {
			return out, api(ports.ErrUsage)
		}
		if a.Parent == nil {
			return out, api(ports.ErrParentTaskControl)
		}
		return a.Parent.Submit(ctx, c, req)
	}
	if a.ActionPolicy.Decide(ports.PolicyTaskAdmission) == ports.PolicyDeny {
		return out, a.ActionPolicy.Require(ports.PolicyTaskAdmission, nil)
	}
	workspace := a.workspaceSource(c, req.SpecSource)
	var repo ports.Repository
	var requestRepo *ports.Repository
	args := map[string]any{"spec": req.RawSpec}
	if workspace {
		if req.After != "" || req.ExpectedRepository != nil || req.RetryFrom != nil {
			return out, api(ports.ErrUsage)
		}
		if err := a.workspaceAuthorized(call, c, ports.OpSubmit, req.SpecSource); err != nil {
			return out, err
		}
	} else {
		repo, err = a.repository(call, c, ports.OpSubmit, req.SpecSource)
		if err != nil {
			return out, err
		}
		if err := requireSubmissionRepository(repo, req.ExpectedRepository); err != nil {
			return out, err
		}
		requestRepo = &repo
		args["repo"] = repo.Alias
		if req.RepoAlias == "" {
			args["repo"] = repo.Root
		}
		if req.SpecDirectory != "" {
			args["spec_directory"] = req.SpecDirectory
		}
	}
	if trustedLocal(c) {
		args["foreground"] = req.Foreground
	}
	if req.After != "" {
		args["after_task_id"] = req.After
	}
	if req.RetryFrom != nil {
		args["retry_from"] = req.RetryFrom
	}
	intent, err := intentFor(c, ports.OpSubmit, req.Key, args, requestRepo, nil)
	if err != nil {
		return out, err
	}
	if workspace && intent != nil {
		id, err := newTaskID(c, intent)
		if err != nil {
			return out, err
		}
		lock, err := atoruntime.WorktreeLockPath(a.StateRoot, id)
		if err != nil {
			return out, err
		}
		if a.Locks == nil {
			return out, api(ports.ErrUnsupportedCapability)
		}
		lease, err := a.Locks.Acquire(call, lock+".admission", true)
		if err != nil {
			return out, err
		}
		defer lease.Release()
	}
	if parent, ok := a.Parent.(*ParentCommands); ok && intent != nil {
		// Parent rows also reserve keys for submissions written before the
		// shared journal covered the local DAG.
		prior, err := parent.Service.Authority.FindParentRequest(call, *intent)
		if err != nil {
			return out, err
		}
		if prior != nil {
			return out, api(ports.ErrRequestConflict)
		}
	}
	var task ports.TaskRecord
	var prep ports.RunPreparation
	var preflight func(context.Context) error
	var effect func(context.Context) (ports.SubmissionReceipt, error)
	var recoveringWorkspace bool
	var materials []string
	repositoryFor := func(id ports.TaskID) ports.Repository {
		if workspace {
			return contract.WorkspaceRepository(a.WorkspaceDir, c.Principal, id)
		}
		return repo
	}

	decode := func(doc ports.JSONDocument) (ports.SubmissionReceipt, error) {
		var w struct {
			Data struct {
				Task ports.TaskBinding
				ID   ports.TaskID `json:"task_id"`
			}
		}
		if json.Unmarshal(doc, &w) != nil {
			return out, api(ports.ErrStateCorrupt)
		}
		id := w.Data.Task.ID
		if id == "" {
			id = w.Data.ID
		}
		b, err := a.boundSubmission(call, c, id, repositoryFor(id))
		if err != nil {
			return out, err
		}
		return decodeSubmit(b)(doc)
	}
	reconcile := func(ctx context.Context, old ports.RequestRecord) (ports.SubmissionReceipt, error) {
		if old.Intent.TaskID == nil {
			return out, api(ports.ErrRequestUnresolved)
		}
		id := *old.Intent.TaskID
		b, err := a.boundSubmission(ctx, c, id, repositoryFor(id))
		if ports.Is(err, ports.ErrNotFound) {
			// An interrupted submit may reserve its ID before a task exists.
			// A retained task must still pass the current task grant.
			if _, lookupErr := a.Rows.Task(ctx, id); ports.Is(lookupErr, ports.ErrNotFound) {
				if workspace {
					if err := preflight(ctx); err != nil {
						return out, err
					}
					if prep.Task.ID != id {
						return out, api(ports.ErrBindingChanged)
					}
					recoveringWorkspace = true
					result, err := effect(ctx)
					if err != nil {
						return out, contract.Error(ports.ErrRequestUnresolved, &id)
					}
					return retain(ctx, a, old.Intent, result)
				}
				return out, contract.Error(ports.ErrRequestUnresolved, &id)
			}
		}
		if err != nil {
			return out, err
		}
		if req.After != "" {
			receipt, err := a.followupReceipt(ctx, b)
			if err != nil {
				return out, err
			}
			return retain(ctx, a, old.Intent, receipt)
		}
		held, heldErr := a.Rows.Task(ctx, id)
		if heldErr != nil {
			return out, heldErr
		}
		if a.ActionPolicy.Decide(ports.PolicyTaskAdmission) == ports.PolicyAsk && held.Summary.Blocker != nil &&
			*held.Summary.Blocker == ports.ErrForbidden {
			// The task row and worktree may have committed before the approval
			// question was written. Reconcile that durable held state without
			// requiring a prepared worker run.
			return retain(ctx, a, old.Intent, ports.SubmissionReceipt{Task: b,
				Detail: ports.JSONDocument(`{"dispatch":"held","launch_state":"not_issued","reason":"FORBIDDEN"}`)})
		}
		run, err := a.preparedRequest(ctx, b, old)
		if err != nil || run.Kind != ports.RunInitial {
			return out, contract.Error(ports.ErrRequestUnresolved, &id)
		}
		l, err := a.reconcileLaunch(ctx, run)
		if err != nil {
			return out, contract.Error(ports.ErrRequestUnresolved, &id)
		}
		return retain(ctx, a, old.Intent, ports.SubmissionReceipt{Task: b, RunID: &run.Binding.RunID, Detail: launchDetail(l)})
	}
	preflight = func(ctx context.Context) error {
		if req.After != "" {
			previous, delegated, err := a.selectTask(ctx, c, ports.OpStatus, targetOf(req.After))
			if err != nil {
				return err
			}
			if delegated != nil || previous.Summary.Task.Repository.Key != repo.Key || previous.Summary.Task.Repository.Root != repo.Root {
				return api(ports.ErrBindingChanged)
			}
		}
		id, err := newTaskID(c, intent)
		if err != nil {
			return err
		}
		repo := repositoryFor(id)
		norm := ports.SpecNormalization{Source: req.SpecSource, Repository: repo}
		var spec ports.FrozenSpec
		if workspace {
			spec, materials, err = a.WorkspaceSpec(req.SpecSource, repo)
		} else {
			spec, err = a.Codec.NormalizeTask(ctx, norm)
		}
		if err != nil {
			return err
		}
		if err = a.validateRetrySource(ctx, c, spec, req.RetryFrom); err != nil {
			return err
		}
		if err = a.preflight(ctx, spec); err != nil {
			return err
		}
		run, err := contract.NewID("run")
		if err != nil {
			return err
		}
		b := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: repo, Owner: c.Principal}
		origin := ports.SubmissionOrigin{Kind: string(c.Origin)}
		if a.Origin != nil {
			origin, err = a.Origin(ctx, c)
			if err != nil {
				return err
			}
		}
		if c.Origin == ports.OriginREST && c.Authority == ports.LocalAuthority && req.Key != nil {
			if binding := contract.FeishuResultBinding(c.Principal, string(*req.Key)); binding != "" {
				origin = ports.SubmissionOrigin{Kind: contract.FeishuTaskOrigin, SessionID: &binding}
			}
		}
		task = ports.TaskRecord{Summary: ports.TaskSummary{Task: b, State: "queued"}, Spec: spec, Origin: origin, Reviewer: spec.Reviewer}
		if intent != nil {
			intent.TaskID, intent.Binding = &b.ID, &b
		}
		prep = ports.RunPreparation{Task: b, RunID: ports.RunID(run), Kind: ports.RunInitial, Frozen: spec, Request: intent}
		return nil
	}
	effect = func(ctx context.Context) (ports.SubmissionReceipt, error) {
		if workspace {
			if err := a.CreateWorkspace(ctx, prep.Task.Repository); err != nil {
				return out, err
			}
		}
		wt, err := a.Worktrees.Create(ctx, prep.Task, prep.Frozen)
		if recoveringWorkspace && ports.Is(err, ports.ErrBusy) {
			wt, err = a.Worktrees.Verify(ctx, wt)
			if err == nil && (wt.Head == nil || *wt.Head != prep.Frozen.Base) {
				err = api(ports.ErrBindingChanged)
			}
		}
		if err != nil {
			return out, err
		}
		task.Worktree, prep.Worktree = &wt, &wt
		admissionAsk := a.ActionPolicy.Decide(ports.PolicyTaskAdmission) == ports.PolicyAsk
		creation := ports.TaskCreation{Task: task, Run: &prep, RetryFrom: req.RetryFrom, InitialMaterials: materials, Submitter: c}
		if admissionAsk {
			// Keep the task and its worktree durable while waiting for the
			// operator. No worker run is prepared or launched before approval.
			creation.Run = nil
		}
		if req.After != "" {
			creation.Run = nil
			creation.Followup = &ports.FollowupIntent{After: req.After, Run: prep.RunID, Version: a.FollowupVersion,
				Spec: prep.Frozen.Digest, Repo: prep.Task.Repository.Key, Root: prep.Task.Repository.Root}
		}
		created, err := a.Runs.CreateTask(ctx, creation)
		if err != nil {
			// A failed database call may have committed. Keep the isolated
			// worktree so its durable task can be reconciled.
			return out, err
		}
		if req.After != "" {
			return a.followupReceipt(ctx, prep.Task)
		}
		if admissionAsk {
			if err := a.holdTaskAdmission(ctx, created, prep.RunID); err != nil {
				return out, err
			}
			blocked, err := a.Rows.Task(ctx, prep.Task.ID)
			if err != nil {
				return out, err
			}
			ports.BindIngress(ctx, blocked.Summary.Task, &prep.RunID, nil)
			return ports.SubmissionReceipt{Task: blocked.Summary.Task,
				Detail: ports.JSONDocument(`{"dispatch":"held","launch_state":"not_issued","reason":"FORBIDDEN"}`)}, nil
		}
		ports.BindIngress(ctx, prep.Task, &prep.RunID, nil)
		l := a.launch(ctx, prep)
		out := ports.SubmissionReceipt{Task: prep.Task, RunID: &prep.RunID, Detail: launchDetail(l)}
		return out, launchJournalError(intent, l)
	}
	out, err = perform(call, a, intent, preflight, effect, reconcile, decode)
	cancel()
	if err == nil && req.Foreground && out.RunID != nil && canWait(out.Detail) {
		out.Detail, err = a.AwaitRun(ctx, *out.RunID)
	}
	return out, err
}

func newTaskID(c ports.Caller, i *ports.RequestIntent) (ports.TaskID, error) {
	if i == nil {
		s, err := contract.NewID("task")
		return ports.TaskID(s), err
	}
	hash, err := contract.Digest([]any{"ato-local-submit-v1", c.Principal, i.Key, i.Digest})
	if err != nil {
		return "", err
	}
	return ports.TaskID("task-" + hash[:32]), nil
}

func (a *Local) boundSubmission(ctx context.Context, c ports.Caller, id ports.TaskID, repo ports.Repository) (ports.TaskBinding, error) {
	if !contract.ValidID(string(id), "task") {
		return ports.TaskBinding{}, api(ports.ErrStateCorrupt)
	}
	t, delegated, err := a.selectTask(ctx, c, ports.OpSubmit, targetOf(id))
	if err != nil {
		return ports.TaskBinding{}, err
	}
	b := t.Summary.Task
	if delegated != nil || b.Repository.Key != repo.Key || b.Repository.Root != repo.Root {
		return ports.TaskBinding{}, api(ports.ErrBindingChanged)
	}
	b.Repository.Alias = repo.Alias
	// The authorized request journal is keyed by the submitting principal.
	// Historical standalone task rows do not carry that principal.
	if b.Owner == "" {
		b.Owner = c.Principal
	}
	return b, nil
}

func canWait(doc ports.JSONDocument) bool {
	var d struct {
		Dispatch string `json:"dispatch"`
	}
	return json.Unmarshal(doc, &d) == nil && d.Dispatch == "started"
}

func (a *Local) Resume(ctx context.Context, c ports.Caller, req ports.ResumeRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	if req.ReuseWorktree != "" && (!trustedLocal(c) || req.Target.ChildTaskID == nil || req.Automatic || req.Expected != nil || req.Key == nil) {
		return out, api(ports.ErrForbidden)
	}
	if req.Force && (!trustedLocal(c) || req.Automatic) {
		return out, api(ports.ErrForbidden)
	}
	call, cancel := context.WithTimeout(ctx, placementTimeout)
	defer cancel()
	t, other, err := a.selectTask(call, c, ports.OpResume, req.Target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Resume(ctx, c, req)
	}
	if req.Foreground && !trustedLocal(c) {
		return out, api(ports.ErrForbidden)
	}
	args := map[string]any{}
	if req.Automatic {
		args["automatic"] = true
	}
	if req.Force {
		args["force"] = true
	}
	if req.Foreground {
		args["foreground"] = true
	}
	if req.Expected != nil {
		args["expected_binding"] = req.Expected
	}
	intent, err := mutationIntent(c, ports.OpResume, req.Mutation, t, args)
	if err != nil {
		return out, err
	}
	if t.Summary.ForegroundClosure == nil && trustedLocal(c) && !req.Automatic && req.Expected == nil &&
		(t.Summary.State == "queued" || t.Summary.State == "stopped") {
		if queue, ok := a.Rows.(ports.LocalFollowups); ok {
			pending, err := queue.Followup(call, t.Summary.Task.ID, a.FollowupVersion)
			if err != nil {
				return out, err
			}
			if pending != nil {
				active, err := a.Rows.ActiveRunID(call, t.Summary.Task.ID)
				if err != nil {
					return out, err
				}
				if active == nil || t.Summary.State == "queued" {
					out, err = a.resumeFollowup(call, t, intent)
					cancel()
					if err == nil && req.Foreground && out.RunID != nil && canWait(out.Detail) {
						out.Detail, err = a.AwaitRun(ctx, *out.RunID)
					}
					return out, err
				}
			}
		}
	}
	var prep ports.RunPreparation
	preflight := func(ctx context.Context) error {
		if t.Summary.ForegroundClosure != nil {
			return api(ports.ErrNotResumable)
		}
		taskID := t.Summary.Task.ID
		active, err := a.Rows.ActiveRunID(ctx, taskID)
		if err != nil {
			return err
		}
		if x := req.Expected; x != nil && (x.OnlyIfBlocked && (t.Stop || t.Summary.State != "blocked") || !ports.Equal(x.Run, active) ||
			!ports.Equal(x.Generation, t.Summary.Task.Generation) || !ports.Equal(x.Epoch, t.Summary.Task.ControlEpoch)) {
			return api(ports.ErrStaleRequest)
		}
		if t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrHostCheckHandoffPending && !req.Force {
			return a.diagnoseHostCheckResume(ctx, t)
		}
		if req.Automatic {
			if t.Stop {
				return api(ports.ErrStopped)
			}
			if t.Summary.State != "blocked" {
				return api(ports.ErrNotResumable)
			}
			witness, ok := a.Rows.(interface {
				RuntimeIdle(context.Context, ports.TaskID, *ports.RunID) (bool, error)
			})
			if !ok {
				return api(ports.ErrUnsupportedCapability)
			}
			idle, err := witness.RuntimeIdle(ctx, taskID, active)
			if err != nil {
				return err
			}
			if !idle {
				return api(ports.ErrExecutionUnknown)
			}
		}
		if active != nil {
			run, err := a.Rows.Run(ctx, *active)
			if err != nil {
				return err
			}
			if run.State != ports.RunSettled || run.Child != nil {
				return api(ports.ErrBusy)
			}
		}
		if t.Worktree == nil || t.Summary.State != "stopped" && t.Summary.State != "blocked" && t.Summary.State != "waiting_input" {
			return api(ports.ErrNotResumable)
		}
		open := "open"
		b := t.Summary.Task
		qs, err := a.Rows.Questions(ctx, &b.ID, &open)
		if err != nil {
			return err
		}
		if len(qs) > 0 {
			return api(ports.ErrNotResumable)
		}
		allQuestions, err := a.Rows.Questions(ctx, &b.ID, nil)
		if err != nil {
			return err
		}
		var admissionRun *ports.RunID
		admissionHeld := false
		if t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrForbidden && active != nil {
			if found, approved := policyQuestionDecision(allQuestions, ports.PolicyTaskAdmission, active); found {
				if !approved {
					return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Operator declined task_admission for this exact operation.")
				}
			} else if a.ActionPolicy.Decide(ports.PolicyTaskAdmission) == ports.PolicyAsk {
				return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Task admission still requires operator approval.")
			}
		} else if t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrForbidden && active == nil {
			var found, approved bool
			found, approved, admissionRun = taskAdmissionDecision(t, allQuestions)
			policy := a.ActionPolicy.Decide(ports.PolicyTaskAdmission)
			if policy == ports.PolicyDeny {
				return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Action policy denies task_admission.")
			}
			if !found && policy == ports.PolicyAsk {
				return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Task admission still requires operator approval.")
			}
			if found && !approved {
				return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Operator declined task_admission for this exact operation.")
			}
			admissionHeld = found && approved
		}
		verificationOnly := false
		if a.ActionPolicy.Decide(ports.PolicyHostCheck) == ports.PolicyAsk && t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrForbidden {
			if found, approved := policyQuestionDecision(allQuestions, ports.PolicyHostCheck, active); found {
				if !approved {
					return contract.ErrorDetail(ports.ErrForbidden, &taskID, "Operator declined host_check for this exact operation.")
				}
				verificationOnly = true
			}
		}
		wt, err := a.Worktrees.Verify(ctx, atoruntime.Worktree(*t.Worktree))
		if err != nil {
			return err
		}
		if verificationOnly && t.Product != nil {
			observed, err := a.Products.Snapshot(ctx, wt)
			if err != nil {
				return err
			}
			if observed.ID != t.Product.ID || observed.Base != t.Product.Base || t.Product.Tree != nil && observed.Tree != nil && *observed.Tree != *t.Product.Tree {
				return api(ports.ErrProductChanged)
			}
		}
		kind := ports.RunResume
		if t.HostGit != nil && !landingRepairContinuation(t.HostGit) {
			if t.HostGit.State == ports.EffectApplied || a.Executor == nil {
				return api(ports.ErrNotResumable)
			}
			inputs, err := a.Material.StoredInputs(ctx, b.ID)
			if err != nil {
				return err
			}
			covered := ports.Revision(0)
			if t.Product != nil && t.Product.InputRevision != nil {
				covered = *t.Product.InputRevision
			}
			if ports.Revision(len(inputs)) > covered {
				return api(ports.ErrInputPending)
			}
			kind = ports.RunHostGit
		} else {
			if err = a.preflight(ctx, t.Spec); err != nil {
				return err
			}
		}
		id, err := contract.NewID("run")
		if err != nil {
			return err
		}
		if admissionHeld {
			// This is the first worker run after an admission hold. Reuse the
			// run ID bound to the approval and use initial-run semantics so the
			// worker does not receive retry-only handoff requirements.
			id = string(*admissionRun)
			kind = ports.RunInitial
		}
		runRequest := intent
		if admissionHeld {
			// The admission was already journaled when the task was created.
			// RunInitial accepts only submit request bindings, so the resume
			// command remains journaled at the application layer while the
			// preparation deliberately has no request binding.
			runRequest = nil
		}
		prep = ports.RunPreparation{Task: b, RunID: ports.RunID(id), Kind: kind, ExpectedRowRevision: t.Revision,
			Frozen: t.Spec, Worktree: &wt, Request: runRequest, VerificationOnly: verificationOnly, ForceHostCheckResume: req.Force}
		if trustedLocal(c) && !req.Automatic {
			prep.FollowupVersion = a.FollowupVersion
		}
		return nil
	}
	effect := func(ctx context.Context) (ports.ControlReceipt, error) {
		_, err := a.Runs.PrepareRun(ctx, prep)
		if err != nil {
			return out, err
		}
		if prep.Kind == ports.RunHostGit {
			// Storage registers this short ref effect to the preparing PID.
			err = a.Executor.Execute(context.WithoutCancel(ctx), prep)
			// A successful call can also mean that a rejected ref was durably
			// recorded. Read the same settlement used by request replay.
			observe, cancelObserve := rpc(context.WithoutCancel(ctx))
			l, observeErr := a.Launcher.ReconcileLaunch(observe, prep)
			cancelObserve()
			if observeErr != nil || l.State == "" {
				l.State = ports.EffectUnknown
			}
			out := receiptFor(prep.Task, &prep.RunID, l.State, launchDetail(l))
			if intent == nil && l.State == ports.EffectUnknown && err != nil {
				return out, err
			}
			return out, launchJournalError(intent, l)
		}
		l := a.launch(ctx, prep)
		return receiptFor(prep.Task, &prep.RunID, l.State, launchDetail(l)), launchJournalError(intent, l)
	}
	reconcile := func(ctx context.Context, old ports.RequestRecord) (ports.ControlReceipt, error) {
		run, err := a.preparedRequest(ctx, t.Summary.Task, old)
		if err != nil {
			return out, err
		}
		l, err := a.reconcileLaunch(ctx, run)
		if err != nil {
			return out, err
		}
		return retain(ctx, a, old.Intent, receiptFor(t.Summary.Task, &run.Binding.RunID, l.State, launchDetail(l)))
	}
	out, err = perform(call, a, intent, preflight, effect, reconcile, decodeControl(t.Summary.Task))
	cancel()
	if err == nil && req.Foreground && out.RunID != nil && canWait(out.Detail) {
		out.Detail, err = a.AwaitRun(ctx, *out.RunID)
	}
	return out, err
}

func landingRepairContinuation(h *ports.GitPublication) bool {
	return task.LandingRepairCandidate(h)
}

func (a *Local) Recheck(ctx context.Context, c ports.Caller, req ports.RecheckRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	call, cancel := rpc(ctx)
	defer cancel()
	target := targetOf(req.TaskID)
	if pin := req.Retained; pin != nil {
		if !trustedLocal(c) {
			return out, api(ports.ErrForbidden)
		}
		if req.ChecksOnly || !contract.ValidID(string(pin.RunID), "run") || !contract.ValidProduct(pin.ProductID) {
			return out, api(ports.ErrUsage)
		}
		target.ChildTaskID = &pin.ChildTaskID
	}
	t, other, err := a.selectTask(call, c, ports.OpRecheck, target)
	if err != nil {
		return out, err
	}
	if other != nil {
		return other.Recheck(ctx, c, req)
	}
	if !trustedLocal(c) {
		return maintenanceEffect(call, a, c, ports.OpRecheck, req.Key, t, map[string]any{"checks_only": req.ChecksOnly}, func(ctx context.Context) (ports.ControlReceipt, error) {
			return a.recheck(ctx, c, t, req.ChecksOnly)
		})
	}
	out, err = a.recheck(call, c, t, req.ChecksOnly)
	cancel()
	if err == nil && out.State == ports.EffectApplied && out.RunID != nil {
		out.Detail, err = a.AwaitRun(ctx, *out.RunID)
	}
	return out, err
}

func (a *Local) recheck(call context.Context, c ports.Caller, t ports.TaskRecord, checksOnly bool) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	p, err := a.PrepareRecheck(call, t, checksOnly)
	if err != nil {
		return out, err
	}
	id, err := contract.NewID("run")
	if err != nil {
		return out, err
	}
	p.RunID = ports.RunID(id)
	if trustedLocal(c) {
		p.FollowupVersion = a.FollowupVersion
	}
	if _, err = a.Runs.PrepareRun(call, p); err != nil {
		return out, err
	}
	l := a.launch(call, p)
	return receiptFor(p.Task, &p.RunID, l.State, launchDetail(l)), nil
}

// PrepareRecheck validates a retained task before reserving a verification run.
func (a *Local) PrepareRecheck(ctx context.Context, t ports.TaskRecord, checksOnly bool) (ports.RunPreparation, error) {
	var out ports.RunPreparation
	if t.Summary.ForegroundClosure != nil {
		return out, api(ports.ErrNotResumable)
	}
	if t.Spec.Contract.CommitOnCompletion && (t.HostGit == nil || t.HostGit.State != ports.EffectApplied) {
		recovery, ok := a.Rows.(ports.VerificationRecoveryReader)
		if !ok {
			return out, api(ports.ErrNotResumable)
		}
		candidate, err := recovery.VerificationRecoveryCandidate(ctx, t.Summary.Task)
		if err != nil {
			return out, err
		}
		if candidate == nil || (checksOnly && t.Reviewer != nil) {
			return out, api(ports.ErrNotResumable)
		}
	}
	if t.Worktree == nil {
		return out, api(ports.ErrNotResumable)
	}
	wt, err := a.Worktrees.Verify(ctx, atoruntime.Worktree(*t.Worktree))
	if err != nil {
		return out, err
	}
	open := "open"
	qs, err := a.Rows.Questions(ctx, &t.Summary.Task.ID, &open)
	if err != nil {
		return out, err
	}
	if len(qs) > 0 {
		return out, api(ports.ErrNotResumable)
	}
	return ports.RunPreparation{Task: t.Summary.Task, Kind: ports.RunRecheck, Frozen: t.Spec,
		Worktree: &wt, ExpectedRowRevision: t.Revision, ChecksOnly: checksOnly, VerificationOnly: true}, nil
}

func (a *Local) preflight(ctx context.Context, spec ports.FrozenSpec) error {
	if a.Preflight != nil {
		return a.Preflight(ctx, spec)
	}
	if spec.Contract.Agent.Kind == ports.ProviderDSH {
		return api(ports.ErrUnsupportedCapability)
	}
	return nil
}

func (a *Local) RetryHostCheck(ctx context.Context, c ports.Caller, target ports.TaskTarget) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	if !trustedLocal(c) || target.ChildTaskID != nil {
		return out, api(ports.ErrForbidden)
	}
	call, cancel := rpc(ctx)
	row, other, err := a.selectTask(call, c, ports.OpResume, target)
	cancel()
	if err != nil {
		return out, err
	}
	executor, ok := a.Executor.(*atoruntime.Executor)
	if other != nil || !ok || a.NodeStore {
		return out, api(ports.ErrUnsupportedCapability)
	}
	return executor.RetryHostCheck(ctx, row.Summary.Task)
}
