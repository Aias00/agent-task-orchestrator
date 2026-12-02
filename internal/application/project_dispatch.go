package application

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

const (
	dispatchLease = time.Minute
	dispatchRetry = 10 * time.Second
)

func (a *Projects) QueueIssueDispatch(ctx context.Context, caller ports.Caller, q ports.QueueIssueDispatch) (out ports.DispatchReceipt, err error) {
	q, err = normalizeIssueDispatch(caller, q)
	if err != nil {
		return out, err
	}
	const operation = "issue.dispatch_queued"
	var issue ports.Issue
	var replay *ports.DispatchReceipt
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if q.Expected < 1 {
			return api(ports.ErrUsage)
		}
		visible, err := a.AuthorizeIssueIn(tx, caller, q.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		replay, _, err = readProjectRequest[ports.DispatchReceipt](tx, caller, q.Key, operation, []any{q.Issue, q.Expected, q})
		if err != nil || replay != nil {
			return err
		}
		if visible.Issue.Revision != q.Expected {
			fields, err := tx.ChangedFields(q.Issue, q.Expected)
			if err != nil {
				return err
			}
			return &ports.IssueConflict{Current: visible.Issue, Fields: fields, Cause: contract.Error(ports.ErrStaleRequest, nil)}
		}
		issue = visible.Issue
		return nil
	})
	if err != nil {
		return out, err
	}
	if replay != nil {
		return *replay, nil
	}
	var continuation *ports.ContinuationEvidence
	if q.Continuation != nil {
		facts, err := a.continuationEvidence(ctx, caller, issue.ID, q.Repository, *q.Continuation)
		if err != nil {
			return out, err
		}
		continuation = &facts
	}
	var planned ports.ProjectDispatchIntent
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		planned, err = a.planIssueDispatch(ctx, tx, caller, issue, q, continuation)
		return err
	})
	if err != nil {
		return out, err
	}
	err = writeProject(ctx, a.Repository, issue.Project, func(tx ports.ProjectWriteTx) error {
		if err := verifyIssueProject(tx, q.Issue, issue.Project); err != nil {
			return err
		}
		out, err = changeIssue(a, tx, caller, q.IssueMutation, ports.IssueWrite, operation, q,
			func(i *ports.Issue, event *ports.IssueEvent) (ports.DispatchReceipt, error) {
				if err := a.dispatchAllowed(tx, planned); err != nil {
					return ports.DispatchReceipt{}, err
				}
				return planned.Receipt, insertPlannedDispatch(tx, event, planned)
			})
		return err
	})
	return out, err
}

func insertPlannedDispatch(tx ports.ProjectWriteTx, event *ports.IssueEvent, planned ports.ProjectDispatchIntent) error {
	if planned.Receipt.State == ports.DispatchDenied {
		event.Kind = "issue.dispatch_denied"
	}
	event.Fields, event.Dispatch = []string{"dispatches"}, planned.Receipt.ID
	return tx.InsertDispatch(planned)
}

func normalizeIssueDispatch(caller ports.Caller, q ports.QueueIssueDispatch) (ports.QueueIssueDispatch, error) {
	if q.Plan != nil && (!validText(q.Plan.Objective, 4096, true) || !validDispatchNotes(q.Plan.Inputs, false) ||
		!validDispatchNotes(q.Plan.Outputs, true) || !validDispatchNotes(q.Plan.Acceptance, true)) {
		return q, api(ports.ErrUsage)
	}
	if r := q.Continuation; r != nil && (!contract.ValidID(string(r.Target.TaskID), "task") ||
		r.Target.ChildTaskID != nil && !contract.ValidID(string(*r.Target.ChildTaskID), "task") ||
		!contract.ValidID(string(r.Run), "run") || !contract.ValidProduct(r.Product) ||
		r.Generation < 0 || !validText(r.Material, 8192, true) || q.Expected < 1) {
		return q, api(ports.ErrUsage)
	}
	if (q.Repository != "" || caller.Authority != ports.LocalAuthority) && !contract.ValidAlias(string(q.Repository)) || !validText(q.Purpose, 256, true) ||
		len(q.Spec) > 1024*1024 || q.Node != nil && !contract.ValidToken(string(*q.Node)) {
		return q, api(ports.ErrUsage)
	}
	doc, err := (contract.Codec{}).StrictObject(q.Spec, ports.ErrInvalidSpec)
	if err != nil {
		return q, err
	}
	q.Spec, err = contract.CanonicalJSON(doc)
	if err != nil {
		return q, err
	}
	parent, err := contract.IsParentSpec(q.Spec)
	if err != nil {
		return q, err
	}
	if q.Repository == "" && (parent || q.Continuation != nil) ||
		caller.Authority == ports.LocalAuthority && q.Node != nil ||
		caller.Authority == ports.ClusterAuthority && (parent && q.Node != nil || !parent && q.Node == nil && len(q.Agents) == 0) {
		return q, api(ports.ErrUsage)
	}
	return q, nil
}

func validDispatchNotes(notes []string, required bool) bool {
	if len(notes) > 32 || required && len(notes) == 0 {
		return false
	}
	return !slices.ContainsFunc(notes, func(note string) bool { return !validText(note, 1024, true) })
}

func (a *Projects) planIssueDispatch(ctx context.Context, tx ports.ProjectReadTx, caller ports.Caller, issue ports.Issue, q ports.QueueIssueDispatch,
	continuation *ports.ContinuationEvidence) (ports.ProjectDispatchIntent, error) {
	p, err := tx.Project(issue.Project)
	if err != nil {
		return ports.ProjectDispatchIntent{}, err
	}
	if q.Repository != "" && !slices.Contains(p.Repositories, q.Repository) {
		return ports.ProjectDispatchIntent{}, api(ports.ErrForbidden)
	}
	parent, err := contract.IsParentSpec(q.Spec)
	if err != nil {
		return ports.ProjectDispatchIntent{}, err
	}
	if continuation != nil {
		q.Spec, err = continuationSpec(q.Spec, *continuation, parent)
		if err != nil {
			return ports.ProjectDispatchIntent{}, err
		}
	}
	src, agents, err := a.freezeTeamPlacement(ctx, tx, caller, issue, q, parent)
	state, failure := ports.DispatchPending, ports.ErrorCode("")
	if err != nil {
		failure = dispatchErrorCode(err)
		if q.Plan == nil || failure != ports.ErrNodeUnavailable && failure != ports.ErrNodeCapacity && failure != ports.ErrUnsupportedCapability {
			return ports.ProjectDispatchIntent{}, err
		}
		state = ports.DispatchDenied
		src.RepoAlias = q.Repository
	}
	dispatchID, err := contract.NewID("dispatch")
	if err != nil {
		return ports.ProjectDispatchIntent{}, err
	}
	receipt := ports.DispatchReceipt{ID: ports.DispatchID(dispatchID), Issue: issue.ID, State: state, Failure: failure}
	key := ports.RequestKey(dispatchID)
	return ports.ProjectDispatchIntent{Receipt: receipt, Caller: caller, Purpose: q.Purpose, Share: q.Share,
		Agents: agents, Plan: q.Plan, Continuation: continuation, Request: ports.SubmitRequest{Key: &key, SpecSource: src}}, nil
}

func (a *Projects) readIssueDispatch(ctx context.Context, caller ports.Caller, issue ports.IssueID, id ports.DispatchID) (out ports.ProjectDispatchIntent, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, caller, issue, ports.IssueRead)
		if err != nil {
			return err
		}
		if visible.Role == ports.ProjectGuest {
			return api(ports.ErrNotFound)
		}
		d, err := tx.Dispatch(id)
		if err != nil {
			return err
		}
		if d.Receipt.Issue != issue || caller.Principal != d.Caller.Principal && visible.Role != ports.ProjectAdmin {
			return api(ports.ErrNotFound)
		}
		out = d
		return nil
	})
	return out, err
}

func (a *Projects) IssueDispatch(ctx context.Context, caller ports.Caller, issue ports.IssueID, id ports.DispatchID) (ports.DispatchReceipt, error) {
	intent, err := a.readIssueDispatch(ctx, caller, issue, id)
	if err != nil || intent.Receipt.Root == "" {
		return intent.Receipt, err
	}
	grantErr := a.AuthorizeIssueTask(ctx, caller, issue, ports.TaskTarget{TaskID: intent.Receipt.Root}, ports.OpStatus)
	if grantErr != nil && !accessDenied(grantErr) {
		return ports.DispatchReceipt{}, grantErr
	}
	// Recheck the issue and dispatch ACL after crossing the authority boundary.
	intent, err = a.readIssueDispatch(ctx, caller, issue, id)
	if grantErr != nil {
		intent.Receipt.Root = ""
	}
	return intent.Receipt, err
}

// ReadyProjectDispatches and DispatchProjectIntent are trusted host-worker
// methods. Public callers use QueueIssueDispatch and IssueDispatch.
func (a *Projects) ReadyProjectDispatches(ctx context.Context, size int) (out []ports.DispatchID, err error) {
	limit, err := pageLimit(size)
	if err != nil {
		return nil, err
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		out, err = tx.ReadyDispatches(limit)
		return err
	})
	return out, err
}

func (a *Projects) claimDispatch(ctx context.Context, id ports.DispatchID) (d ports.ProjectDispatchIntent, project ports.ProjectID, claimed bool, err error) {
	var issue ports.IssueID
	if _, ok := a.Repository.(ports.ScopedProjectRepository); ok {
		err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			prefetched, err := tx.Dispatch(id)
			if isCode(err, ports.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			issue = prefetched.Receipt.Issue
			project, err = dispatchIssueProject(tx, prefetched)
			return err
		})
		if err != nil {
			return
		}
	}
	err = dispatchWriteProject(ctx, a.Repository, project, func(tx ports.ProjectWriteTx) error {
		d, err = tx.Dispatch(id)
		if err != nil {
			return err
		}
		if err := verifyDispatchProject(tx, d, issue, project); err != nil {
			return err
		}
		switch d.Receipt.State {
		case ports.DispatchAccepted, ports.DispatchDenied, ports.DispatchLinkBlocked:
			return nil
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		if d.LeaseUntil.After(now) {
			return api(ports.ErrBusy)
		}
		d.Attempt++
		d.Receipt.State, d.Receipt.Failure = ports.DispatchInFlight, ""
		d.LeaseUntil = now.Add(dispatchLease)
		claimed = true
		return tx.UpdateDispatch(d, d.Attempt-1)
	})
	return
}

func dispatchIssueProject(tx ports.ProjectReadTx, d ports.ProjectDispatchIntent) (ports.ProjectID, error) {
	// The SQL repository exposes IssueRecord on its read transaction, so a
	// claimed dispatch can settle even after the initiating grant is revoked.
	if reader, ok := tx.(interface {
		IssueRecord(ports.IssueID) (ports.Issue, error)
	}); ok {
		issue, err := reader.IssueRecord(d.Receipt.Issue)
		if isCode(err, ports.ErrNotFound) {
			return "", nil
		}
		return issue.Project, err
	}
	visible, err := tx.Issue(d.Receipt.Issue, d.Caller.Principal)
	if accessDenied(err) {
		return "", nil
	}
	return visible.Issue.Project, err
}

func verifyDispatchProject(tx ports.ProjectWriteTx, d ports.ProjectDispatchIntent, issue ports.IssueID, project ports.ProjectID) error {
	if project != "" && d.Receipt.Issue != issue {
		return api(ports.ErrBindingChanged)
	}
	return verifyIssueProject(tx, d.Receipt.Issue, project)
}

func dispatchProjects(project ports.ProjectID, d ports.ProjectDispatchIntent) []ports.ProjectID {
	if project == "" {
		return nil
	}
	if trigger := dispatchTriggerProject(d); trigger != "" && trigger != project {
		return []ports.ProjectID{project, trigger}
	}
	return []ports.ProjectID{project}
}

func dispatchTriggerProject(d ports.ProjectDispatchIntent) ports.ProjectID {
	if d.Trigger == nil {
		return ""
	}
	return d.Trigger.Project
}

func (a *Projects) dispatchAllowed(tx ports.ProjectReadTx, d ports.ProjectDispatchIntent) error {
	if d.Trigger != nil {
		reason, err := a.currentTrigger(context.Background(), tx, *d.Trigger)
		if err != nil {
			return err
		}
		if reason != "" {
			return api(ports.ErrForbidden)
		}
	}
	i, err := a.AuthorizeIssueIn(tx, d.Caller, d.Receipt.Issue, ports.IssueWrite)
	if err != nil {
		return err
	}
	p, err := tx.Project(i.Issue.Project)
	if err != nil {
		return err
	}
	if d.Request.RepoAlias != "" && !slices.Contains(p.Repositories, d.Request.RepoAlias) {
		return api(ports.ErrForbidden)
	}
	if d.Continuation != nil {
		if err := a.requirePrimaryTeamLink(tx, i.Issue.ID, d.Continuation.Target.TaskID); err != nil {
			return err
		}
	}
	for _, placement := range d.Agents {
		agent, err := usableAgent(tx, p.ID, d.Caller, placement.Agent, d.Request.RepoAlias)
		if err != nil {
			return err
		}
		if len(agent.Nodes) > 0 && (placement.Node == nil || !slices.Contains(agent.Nodes, *placement.Node)) {
			return api(ports.ErrForbidden)
		}
	}
	return nil
}

func (a *Projects) markIssued(ctx context.Context, d ports.ProjectDispatchIntent, project ports.ProjectID, repo *ports.Repository) (ports.ProjectDispatchIntent, error) {
	err := writeProjects(ctx, a.Repository, dispatchProjects(project, d), true, func(tx ports.ProjectWriteTx) error {
		current, err := tx.Dispatch(d.Receipt.ID)
		if err != nil {
			return err
		}
		if err := verifyDispatchProject(tx, current, d.Receipt.Issue, project); err != nil {
			return err
		}
		if project != "" && dispatchTriggerProject(current) != dispatchTriggerProject(d) {
			return api(ports.ErrBindingChanged)
		}
		if err := a.dispatchAllowed(tx, d); err != nil {
			return err
		}
		now, err := tx.Now()
		if err != nil {
			return err
		}
		if current.Attempt != d.Attempt || current.Receipt.State != ports.DispatchInFlight || !current.LeaseUntil.After(now) {
			return api(ports.ErrLeaseLost)
		}
		frozen := current.Request.ExpectedRepository
		if frozen != nil && (repo == nil || *frozen != *repo) || d.Caller.Authority == ports.LocalAuthority && d.Request.RepoAlias != "" && repo == nil {
			return api(ports.ErrBindingChanged)
		}
		d.Issued, d.Request.ExpectedRepository = true, repo
		return tx.UpdateDispatch(d, d.Attempt)
	})
	return d, err
}

func (a *Projects) DispatchProjectIntent(ctx context.Context, id ports.DispatchID) (ports.DispatchReceipt, error) {
	if a.Tasks == nil {
		return ports.DispatchReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	started := time.Now()
	d, project, claimed, err := a.claimDispatch(ctx, id)
	if err != nil || !claimed {
		return d.Receipt, err
	}
	call, cancel := context.WithDeadline(ctx, started.Add(dispatchLease))
	defer cancel()

	for _, agent := range d.Agents {
		if agent.Node == nil || agent.Instance == "" {
			continue
		}
		if d.Request.ExpectedNodeInstances == nil {
			d.Request.ExpectedNodeInstances = map[ports.NodeID]ports.InstanceID{}
		}
		current := d.Request.ExpectedNodeInstances[*agent.Node]
		if current != "" && current != agent.Instance {
			return a.finishDispatch(ctx, d, project, nil, api(ports.ErrBindingChanged), !d.Issued)
		}
		d.Request.ExpectedNodeInstances[*agent.Node] = agent.Instance
	}
	if d.Trigger != nil && !a.LegacyBusiness {
		if !d.Issued {
			return a.finishDispatch(ctx, d, project, nil, api(ports.ErrUnsupportedCapability), true)
		}
		task, err := a.Tasks.Lookup(call, d.Caller, d.Request)
		return a.finishDispatch(ctx, d, project, task, err, false)
	}
	if d.Issued {
		task, err := a.Tasks.Lookup(call, d.Caller, d.Request)
		if err != nil || task != nil {
			return a.finishDispatch(ctx, d, project, task, err, false)
		}
	}
	err = a.Repository.Read(call, func(tx ports.ProjectReadTx) error { return a.dispatchAllowed(tx, d) })
	if err != nil {
		return a.finishDispatch(ctx, d, project, nil, err, true)
	}
	repo, err := a.Tasks.Prepare(call, d.Caller, d.Request.SpecSource)
	if err != nil {
		return a.finishDispatch(ctx, d, project, nil, err, true)
	}
	if err := a.checkFrozenTeamRequirements(call, d); err != nil {
		return a.finishDispatch(ctx, d, project, nil, err, true)
	}
	if d.Continuation != nil {
		facts, err := a.continuationEvidence(call, d.Caller, d.Receipt.Issue, d.Request.RepoAlias, d.Continuation.Continuation)
		if err != nil {
			return a.finishDispatch(ctx, d, project, nil, err, true)
		}
		if facts.Commit != d.Continuation.Commit || facts.InputSHA != d.Continuation.InputSHA ||
			!record.Equal(facts.InputRevision, d.Continuation.InputRevision) {
			return a.finishDispatch(ctx, d, project, nil, api(ports.ErrBindingChanged), true)
		}
	}
	issued, err := a.markIssued(call, d, project, repo)
	if err != nil {
		return a.finishDispatch(ctx, d, project, nil, err, true)
	}
	receipt, err := a.Tasks.Submit(call, d.Caller, issued.Request)
	if err != nil {
		if definitiveDispatchDenial(err) {
			binding, lookupErr := a.Tasks.Lookup(call, d.Caller, issued.Request)
			if lookupErr == nil {
				return a.finishDispatch(ctx, issued, project, binding, err, binding == nil)
			}
		}
		return a.finishDispatch(ctx, issued, project, nil, err, false)
	}
	return a.finishDispatch(ctx, issued, project, &receipt.Task, nil, false)
}

func dispatchErrorCode(err error) ports.ErrorCode {
	var e *ports.APIError
	if errors.As(err, &e) {
		return e.Code
	}
	return ports.ErrRequestUnresolved
}

func definitiveDispatchDenial(err error) bool {
	return accessDenied(err) || isCode(err, ports.ErrInvalidSpec) || isCode(err, ports.ErrInvalidRepo) ||
		isCode(err, ports.ErrUsage) || isCode(err, ports.ErrBindingChanged) || isCode(err, ports.ErrUnsupportedCapability) ||
		isCode(err, ports.ErrUnsupportedVersion) || isCode(err, ports.ErrInvalidJSON) || isCode(err, ports.ErrHostGitScopeUnsupported) ||
		isCode(err, ports.ErrStopped) || isCode(err, ports.ErrStaleRequest) || isCode(err, ports.ErrChecksRequired)
}

func (a *Projects) finishDispatch(ctx context.Context, d ports.ProjectDispatchIntent, project ports.ProjectID, binding *ports.TaskBinding, cause error, confirmedAbsent bool) (out ports.DispatchReceipt, err error) {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var linkErr error
	finish := func(tx ports.ProjectWriteTx) error {
		current, err := tx.Dispatch(d.Receipt.ID)
		if err != nil {
			return err
		}
		if err := verifyDispatchProject(tx, current, d.Receipt.Issue, project); err != nil {
			return err
		}
		if project != "" && dispatchTriggerProject(current) != dispatchTriggerProject(d) {
			return api(ports.ErrBindingChanged)
		}
		if current.Attempt != d.Attempt || current.Receipt.State != ports.DispatchInFlight {
			return api(ports.ErrLeaseLost)
		}
		current.LeaseUntil = time.Time{}
		var linkAdded bool
		switch {
		case binding != nil && rootTask(*binding) && (binding.Owner == "" || binding.Owner == current.Caller.Principal):
			linkAdded, err = a.settleDispatchLink(tx, &current, *binding)
			if err != nil {
				linkErr = err
				return err
			}
		case confirmedAbsent && definitiveDispatchDenial(cause):
			current.Receipt.State = ports.DispatchDenied
			current.Receipt.Failure = dispatchErrorCode(cause)
		case current.Issued:
			current.Receipt.State = ports.DispatchUnknown
			current.Receipt.Failure = dispatchErrorCode(cause)
			now, err := tx.Now()
			if err != nil {
				return err
			}
			current.LeaseUntil = now.Add(dispatchRetry)
		default:
			current.Receipt.State = ports.DispatchPending
			current.Receipt.Failure = dispatchErrorCode(cause)
			now, err := tx.Now()
			if err != nil {
				return err
			}
			current.LeaseUntil = now.Add(dispatchRetry)
		}
		out = current.Receipt
		if err := tx.UpdateDispatch(current, d.Attempt); err != nil {
			return err
		}
		switch out.State {
		case ports.DispatchAccepted, ports.DispatchDenied, ports.DispatchLinkBlocked:
			issue, err := tx.IssueRecord(out.Issue)
			if err != nil {
				return err
			}
			event := ports.IssueEvent{Issue: out.Issue, Revision: issue.Revision, Actor: current.Caller.Principal,
				Kind: "issue.dispatch_" + string(out.State), Dispatch: out.ID, At: time.Now().UTC()}
			if linkAdded {
				issue.Revision++
				if err := tx.UpdateIssue(issue, event.Revision); err != nil {
					return err
				}
				event.Revision, event.Fields = issue.Revision, []string{"task_links"}
			}
			return tx.AppendEvent(event)
		}
		return nil
	}
	scope := dispatchProjects(project, d)
	err = writeProjects(settle, a.Repository, scope, true, finish)
	if project != "" && linkErr != nil && isCode(err, ports.ErrRequestConflict) {
		// A concurrent cross-project link may have won the unique root.
		// Re-read it in a new transaction to record the blocked dispatch.
		err = writeProjects(settle, a.Repository, scope, true, finish)
	}
	return out, err
}

func (a *Projects) settleDispatchLink(tx ports.ProjectWriteTx, d *ports.ProjectDispatchIntent, task ports.TaskBinding) (bool, error) {
	link := ports.IssueTaskLink{Issue: d.Receipt.Issue, Control: a.Repository.Control(), Root: task.ID,
		Primary: true, Purpose: d.Purpose, RequestKey: *d.Request.Key, Owner: d.Caller.Principal, Actor: d.Caller.Principal}
	if d.Share {
		err := a.dispatchAllowed(tx, *d)
		if err != nil && !accessDenied(err) {
			return false, err
		}
		link.Shared = err == nil
	}

	prior, err := tx.PrimaryLink(link.Control, link.Root)
	if err != nil {
		return false, err
	}
	d.Receipt.Root, d.Receipt.Failure = task.ID, ""
	if prior.Root != "" && (prior.Issue != link.Issue || prior.Owner != link.Owner ||
		prior.RequestKey != "" && prior.RequestKey != link.RequestKey) {
		d.Receipt.State, d.Receipt.Failure = ports.DispatchLinkBlocked, ports.ErrRequestConflict
		return false, nil
	}
	// Recording an authoritative admission is safe even if the collaboration
	// membership was revoked while the task controller was committing.
	switch {
	case prior.Root == "":
		err = tx.PutLink(link)
	case prior.RequestKey == "":
		// The owner linked this root while the response was in flight. Keep
		// the owner's current purpose and sharing choice.
		prior.RequestKey = link.RequestKey
		prior.Actor = link.Actor
		err = tx.PutLink(prior)
	}
	if err != nil {
		return false, err
	}
	d.Receipt.State = ports.DispatchAccepted
	return prior.Root == "", nil
}

// IssueDispatchAgents returns the placement frozen at queue time under the
// same issue and dispatch privacy rules as the receipt.
func (a *Projects) IssueDispatchAgents(ctx context.Context, caller ports.Caller, issue ports.IssueID, id ports.DispatchID) ([]ports.BoundTeamAgent, error) {
	intent, err := a.readIssueDispatch(ctx, caller, issue, id)
	return intent.Agents, err
}

// IssueDispatchDetail exposes the frozen plan and selection alongside the native receipt.
func (a *Projects) IssueDispatchDetail(ctx context.Context, c ports.Caller, issue ports.IssueID, id ports.DispatchID) (out ports.IssueDispatchDetail, err error) {
	out.DispatchReceipt, err = a.IssueDispatch(ctx, c, issue, id)
	if err != nil {
		return out, err
	}
	intent, err := a.readIssueDispatch(ctx, c, issue, id)
	if err != nil {
		return out, err
	}
	if source := intent.Continuation; source != nil {
		if err := a.AuthorizeIssueTask(ctx, c, issue, ports.TaskTarget(source.Target), ports.OpEvidence); err != nil {
			if !accessDenied(err) {
				return out, err
			}
			intent.Continuation = nil
		}
	}
	out.Actor, out.Purpose, out.Repository = intent.Caller.Principal, intent.Purpose, intent.Request.RepoAlias
	out.Agents, out.Plan, out.Continuation = intent.Agents, intent.Plan, intent.Continuation
	return out, nil
}

// IssueWorkerAgent reads the selected worker revision frozen by the original
// native admission. Changes to the pool do not rewrite attribution.
func (a *Projects) IssueWorkerAgent(ctx context.Context, c ports.Caller, issue ports.IssueID, root ports.TaskID, child string) (out *ports.TeamRef, err error) {
	if err := a.AuthorizeIssueTask(ctx, c, issue, ports.TaskTarget{TaskID: root}, ports.OpStatus); err != nil {
		return nil, err
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, issue, ports.IssueRead)
		if err != nil || visible.Role == ports.ProjectGuest {
			return err
		}
		link, err := tx.PrimaryLink(a.Repository.Control(), root)
		if err != nil || link.Issue != issue || !contract.ValidID(string(link.RequestKey), "dispatch") {
			return err
		}
		intent, err := tx.Dispatch(ports.DispatchID(link.RequestKey))
		if err != nil {
			if isCode(err, ports.ErrNotFound) {
				return nil
			}
			return err
		}
		if intent.Receipt.Root != root || intent.Receipt.Issue != issue || intent.Receipt.State != ports.DispatchAccepted {
			return api(ports.ErrBindingChanged)
		}
		for _, selected := range intent.Agents {
			if selected.Child == child && selected.Reviewer == "" && selected.Role == ports.ProcessWorker {
				ref := selected.Agent
				out = &ref
				break
			}
		}
		return nil
	})
	return out, err
}
