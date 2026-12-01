package application

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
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
<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		out, err = changeIssue(a, tx, caller, q.IssueMutation, ports.IssueWrite, "issue.dispatch_queued", q,
			func(i *ports.Issue, event *ports.IssueEvent) (ports.DispatchReceipt, error) {
				return insertIssueDispatch(tx, caller, i.ID, i.Project, event, q)
=======
	q.Spec, err = contract.CanonicalJSON(doc)
	if err != nil {
		return out, err
	}
	parent, err := contract.IsParentSpec(q.Spec)
	if err != nil {
		return out, err
	}
	if caller.Authority == ports.LocalAuthority && q.Node != nil ||
		caller.Authority == ports.ClusterAuthority && (parent && q.Node != nil || !parent && q.Node == nil && len(q.Agents) == 0) {
		return out, api(ports.ErrUsage)
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		out, err = changeIssue(a, tx, caller, q.IssueMutation, ports.IssueWrite, "issue.dispatch_queued", q,
			func(i *ports.Issue, event *ports.IssueEvent) (ports.DispatchReceipt, error) {
				p, err := tx.Project(i.Project)
				if err != nil {
					return ports.DispatchReceipt{}, err
				}
				if !slices.Contains(p.Repositories, q.Repository) {
					return ports.DispatchReceipt{}, api(ports.ErrForbidden)
				}
				src, agents, err := a.freezeTeamPlacement(ctx, tx, caller, *i, q, parent)
				if err != nil {
					return ports.DispatchReceipt{}, err
				}
				id, err := contract.NewID("dispatch")
				if err != nil {
					return ports.DispatchReceipt{}, err
				}
				receipt := ports.DispatchReceipt{ID: ports.DispatchID(id), Issue: i.ID, State: ports.DispatchPending}
				key := ports.RequestKey(id)
				intent := ports.ProjectDispatchIntent{Receipt: receipt, Caller: caller, Purpose: q.Purpose, Share: q.Share, Agents: agents,
					Request: ports.SubmitRequest{Key: &key, SpecSource: src}}
				event.Fields = []string{"dispatches"}
				return receipt, tx.InsertDispatch(intent)
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
			})
		return err
	})
	return out, err
}

<<<<<<< dc455d7b62620fa40e4915a5682205894b3faae2
func normalizeIssueDispatch(caller ports.Caller, q ports.QueueIssueDispatch) (ports.QueueIssueDispatch, error) {
	if !contract.ValidAlias(string(q.Repository)) || !validText(q.Purpose, 256, true) ||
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
	if caller.Authority == ports.LocalAuthority && q.Node != nil ||
		caller.Authority == ports.ClusterAuthority && (q.Node == nil) != parent {
		return q, api(ports.ErrUsage)
	}
	return q, nil
}

func insertIssueDispatch(tx ports.ProjectWriteTx, caller ports.Caller, id ports.IssueID, project ports.ProjectID, event *ports.IssueEvent, q ports.QueueIssueDispatch) (ports.DispatchReceipt, error) {
	p, err := tx.Project(project)
	if err != nil {
		return ports.DispatchReceipt{}, err
	}
	if !slices.Contains(p.Repositories, q.Repository) {
		return ports.DispatchReceipt{}, api(ports.ErrForbidden)
	}
	dispatchID, err := contract.NewID("dispatch")
	if err != nil {
		return ports.DispatchReceipt{}, err
	}
	receipt := ports.DispatchReceipt{ID: ports.DispatchID(dispatchID), Issue: id, State: ports.DispatchPending}
	key := ports.RequestKey(dispatchID)
	intent := ports.ProjectDispatchIntent{Receipt: receipt, Caller: caller, Purpose: q.Purpose, Share: q.Share,
		Request: ports.SubmitRequest{Key: &key, SpecSource: ports.SpecSource{RepoAlias: q.Repository, Node: q.Node, RawSpec: q.Spec}}}
	event.Fields, event.Dispatch = []string{"dispatches"}, receipt.ID
	return receipt, tx.InsertDispatch(intent)
}

func (a *Projects) readIssueDispatch(ctx context.Context, caller ports.Caller, issue ports.IssueID, id ports.DispatchID) (out ports.DispatchReceipt, err error) {
=======
func (a *Projects) readIssueDispatch(ctx context.Context, caller ports.Caller, issue ports.IssueID, id ports.DispatchID) (out ports.ProjectDispatchIntent, err error) {
>>>>>>> 2932e1c23a438b98bc6128eb476b774c21b1565b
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

func (a *Projects) claimDispatch(ctx context.Context, id ports.DispatchID) (d ports.ProjectDispatchIntent, claimed bool, err error) {
	err = a.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		d, err = tx.Dispatch(id)
		if err != nil {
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

func (a *Projects) dispatchAllowed(tx ports.ProjectReadTx, d ports.ProjectDispatchIntent) error {
	if d.Trigger != nil {
		reason, err := a.currentTrigger(tx, *d.Trigger)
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
	if !slices.Contains(p.Repositories, d.Request.RepoAlias) {
		return api(ports.ErrForbidden)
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

func (a *Projects) markIssued(ctx context.Context, d ports.ProjectDispatchIntent, repo *ports.Repository) (ports.ProjectDispatchIntent, error) {
	err := a.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.dispatchAllowed(tx, d); err != nil {
			return err
		}
		current, err := tx.Dispatch(d.Receipt.ID)
		if err != nil {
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
		if frozen != nil && (repo == nil || *frozen != *repo) || d.Caller.Authority == ports.LocalAuthority && repo == nil {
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
	d, claimed, err := a.claimDispatch(ctx, id)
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
			return a.finishDispatch(ctx, d, nil, api(ports.ErrBindingChanged))
		}
		d.Request.ExpectedNodeInstances[*agent.Node] = agent.Instance
	}
	if d.Issued {
		task, err := a.Tasks.Lookup(call, d.Caller, d.Request)
		if err != nil || task != nil {
			return a.finishDispatch(ctx, d, task, err)
		}
	}
	err = a.Repository.Read(call, func(tx ports.ProjectReadTx) error { return a.dispatchAllowed(tx, d) })
	if err != nil {
		return a.finishDispatch(ctx, d, nil, err)
	}
	repo, err := a.Tasks.Prepare(call, d.Caller, d.Request.SpecSource)
	if err != nil {
		return a.finishDispatch(ctx, d, nil, err)
	}
	issued, err := a.markIssued(call, d, repo)
	if err != nil {
		return a.finishDispatch(ctx, d, nil, err)
	}
	receipt, err := a.Tasks.Submit(call, d.Caller, issued.Request)
	if err != nil {
		return a.finishDispatch(ctx, issued, nil, err)
	}
	return a.finishDispatch(ctx, issued, &receipt.Task, nil)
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
		isCode(err, ports.ErrUnsupportedVersion) || isCode(err, ports.ErrInvalidJSON) || isCode(err, ports.ErrHostGitScopeUnsupported)
}

func (a *Projects) finishDispatch(ctx context.Context, d ports.ProjectDispatchIntent, binding *ports.TaskBinding, cause error) (out ports.DispatchReceipt, err error) {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = a.Repository.DispatchWrite(settle, func(tx ports.ProjectWriteTx) error {
		current, err := tx.Dispatch(d.Receipt.ID)
		if err != nil {
			return err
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
				return err
			}
		case current.Issued:
			current.Receipt.State = ports.DispatchUnknown
			current.Receipt.Failure = dispatchErrorCode(cause)
			now, err := tx.Now()
			if err != nil {
				return err
			}
			current.LeaseUntil = now.Add(dispatchRetry)
		case definitiveDispatchDenial(cause):
			current.Receipt.State = ports.DispatchDenied
			current.Receipt.Failure = dispatchErrorCode(cause)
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
	})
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
