package application

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func sameTeamTarget(a, b ports.TeamTaskTarget) bool {
	if a.TaskID != b.TaskID {
		return false
	}
	if a.ChildTaskID == nil || b.ChildTaskID == nil {
		return a.ChildTaskID == b.ChildTaskID
	}
	return *a.ChildTaskID == *b.ChildTaskID
}

func (a *Projects) ReadIssueWorkflow(ctx context.Context, c ports.Caller, id ports.IssueID) (*ports.IssueWorkflow, error) {
	return a.projectIssueWorkflow(ctx, c, id, nil)
}

func (a *Projects) IssueRepairForInbox(ctx context.Context, c ports.Caller, id ports.IssueID) (out *ports.IssueRepair, pending bool, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, id, ports.IssueWrite)
		if err != nil {
			return err
		}
		flow, err := tx.Workflow(id)
		if err != nil || flow == nil || !flow.Repair.Pending() {
			return err
		}
		pending = true
		r := flow.Repair
		allowed, err := a.teamEvidenceVisible(ctx, tx, c, id, r.Request.Target)
		if err != nil || !allowed {
			return err
		}
		if r.AwaitingReceipt() && visible.Role == ports.ProjectAdmin {
			out = r
			return nil
		}
		if r.ApplyKey != "" && r.Approver != c.Principal {
			return nil
		}
		if err := a.authorizeRepairApprover(ctx, tx, c, id, r); err != nil {
			return err
		}
		out = r
		return nil
	})
	if accessDenied(err) {
		return nil, pending, nil
	}
	return out, pending, err
}

func (a *Projects) authorizeRepairApprover(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, id ports.IssueID, r *ports.IssueRepair) error {
	p, err := a.principal(tx, c)
	if err != nil {
		return err
	}
	target := ports.TaskTarget(r.Request.Target)
	link, err := tx.PrimaryLink(a.Repository.Control(), target.TaskID)
	if err != nil {
		return err
	}
	if p.Kind != ports.HumanPrincipal || link.Issue != id || link.Owner != c.Principal || a.Tasks == nil {
		return api(ports.ErrForbidden)
	}
	binding, err := a.Tasks.AuthorizeTask(ctx, c, target, ports.OpResume)
	if err != nil {
		return err
	}
	if !bindingForTarget(binding, target) || !r.Standalone && binding.Owner != c.Principal {
		return api(ports.ErrForbidden)
	}
	if r.Standalone {
		binding, err := a.Tasks.AuthorizeTask(ctx, c, target, ports.OpInputAdd)
		if err != nil {
			return err
		}
		if !bindingForTarget(binding, target) {
			return api(ports.ErrForbidden)
		}
	}
	return nil
}

// Project a retained action result on every response, including replays, using
// the current issue and native task grants. The stored decision is untouched.
func (a *Projects) projectIssueWorkflow(ctx context.Context, c ports.Caller, id ports.IssueID, retained *ports.IssueWorkflow) (out *ports.IssueWorkflow, err error) {
	var repairTarget *ports.TeamTaskTarget
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		_, err := a.AuthorizeIssueIn(tx, c, id, ports.IssueWrite)
		if err != nil {
			return err
		}
		if retained == nil {
			out, err = tx.Workflow(id)
		} else {
			copy := *retained
			out = &copy
		}
		if err != nil || out == nil {
			return err
		}
		if out.Repair != nil {
			if err := a.requirePrimaryTeamLink(tx, id, out.Repair.Request.Target.TaskID); err != nil {
				if !accessDenied(err) {
					return err
				}
				out.Repair = nil
			} else {
				target := out.Repair.Request.Target
				repairTarget = &target
			}
		}
		if out.Evidence != nil {
			allowed, err := a.teamEvidenceVisible(ctx, tx, c, id, out.Evidence.Target)
			if err != nil {
				return err
			}
			if !allowed {
				out.Evidence = nil
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return out, nil
	}
	if repairTarget != nil {
		if a.Tasks == nil {
			out.Repair = nil
		} else if _, err := a.Tasks.AuthorizeTask(ctx, c, ports.TaskTarget(*repairTarget), ports.OpStatus); err != nil {
			if !accessDenied(err) {
				return out, err
			}
			out.Repair = nil
		}
	}
	// Older workflows can still hold evidence written by the retired advance action.
	if out.Evidence == nil {
		return out, nil
	}
	if a.TeamTasks == nil {
		out.Blocked = "task_evidence_unavailable"
		return out, nil
	}
	facts, err := a.TeamTasks.TeamFacts(ctx, c, out.Evidence.Target)
	if err != nil {
		if !accessDenied(err) {
			return nil, err
		}
		out.Evidence = nil
		return out, nil
	}
	if !sameTeamProduct(*out.Evidence, facts) && out.Blocked == "" {
		out.Blocked = "product_changed"
	}
	return out, nil
}

func sameTeamProduct(a, b ports.TeamTaskFacts) bool {
	return a.Product != "" && a.Product == b.Product && a.Generation == b.Generation && a.Run != nil && b.Run != nil && *a.Run == *b.Run && !b.Stopped
}

func (a *Projects) requirePrimaryTeamLink(tx ports.ProjectReadTx, id ports.IssueID, root ports.TaskID) error {
	link, err := tx.PrimaryLink(a.Repository.Control(), root)
	if err != nil {
		return err
	}
	if link.Issue != id {
		return api(ports.ErrNotFound)
	}
	return nil
}

type prefetchedTeam struct {
	facts       *ports.TeamTaskFacts
	factsTarget ports.TeamTaskTarget
	preview     *ports.GraphReceipt
	receipt     *ports.GraphReceipt
	hasReceipt  bool
	reconciled  ports.RequestKey
}

func (a *Projects) prefetchTeamAction(ctx context.Context, write func(context.Context, func(ports.ProjectWriteTx) error) error,
	c ports.Caller, q ports.IssueTeamAction) (pre prefetchedTeam, replayed bool, replayOut ports.IssueWorkflow, err error) {
	var (
		needFacts, needPreview, needReconcile bool
		factsTarget                           ports.TeamTaskTarget
		previewReq                            ports.GraphRepair
		reconcileTarget                       ports.TeamTaskTarget
		reconcileApprover                     ports.PrincipalID
		reconcileKey                          ports.RequestKey
		issueID                               ports.IssueID
	)
	err = write(ctx, func(tx ports.ProjectWriteTx) error {
		person, err := a.principal(tx, c)
		if err != nil {
			return err
		}
		if person.Kind != ports.HumanPrincipal {
			return api(ports.ErrForbidden)
		}
		if q.Expected < 1 {
			return api(ports.ErrUsage)
		}
		visible, err := a.AuthorizeIssueIn(tx, c, q.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		replayOut, replayed, err = projectReplay[ports.IssueWorkflow](tx, c, q.Key, "team."+q.Action, []any{q.Issue, q.Expected, q})
		if err != nil || replayed {
			return err
		}
		i := visible.Issue
		if i.Revision != q.Expected {
			return nil
		}
		flow, err := tx.Workflow(i.ID)
		if err != nil {
			return err
		}
		if q.Action == "propose_repair" {
			if q.Repair == nil || i.Stage == ports.IssueArchived {
				return api(ports.ErrUsage)
			}
			if flow != nil && flow.Repair.Pending() {
				return api(ports.ErrBusy)
			}
			if a.TeamTasks == nil {
				return api(ports.ErrUnsupportedCapability)
			}
			if err := a.requirePrimaryTeamLink(tx, i.ID, q.Repair.Target.TaskID); err != nil {
				return err
			}
			previewReq = *q.Repair
			previewReq.Reason = q.Reason
			needFacts, factsTarget = true, previewReq.Target
			needPreview = previewReq.Target.ChildTaskID != nil
			return nil
		}
		if flow == nil {
			return nil
		}
		issueID = i.ID
		if err := a.projectRole(tx, c, i.Project, ports.IssueAdmin); err != nil {
			return err
		}
		repair := flow.Repair
		if !repair.AwaitingReceipt() {
			return api(ports.ErrNotResumable)
		}
		if a.TeamTasks == nil {
			return api(ports.ErrUnsupportedCapability)
		}
		if err := a.requirePrimaryTeamLink(tx, i.ID, repair.Request.Target.TaskID); err != nil {
			return err
		}
		needReconcile = !repair.Standalone
		reconcileTarget, reconcileApprover, reconcileKey = repair.Request.Target, repair.Approver, repair.ApplyKey
		return nil
	})
	if err != nil || replayed {
		return pre, replayed, replayOut, err
	}
	if needFacts {
		facts, err := a.TeamTasks.TeamFacts(ctx, c, factsTarget)
		if err != nil {
			return pre, false, replayOut, err
		}
		pre.facts, pre.factsTarget = &facts, factsTarget
	}
	if previewReq.Review != nil {
		validator, ok := a.TeamTasks.(interface {
			ValidateAttemptReview(context.Context, ports.Caller, ports.GraphRepair) error
		})
		if !ok {
			return pre, false, replayOut, api(ports.ErrUnsupportedCapability)
		}
		if err := validator.ValidateAttemptReview(ctx, c, previewReq); err != nil {
			return pre, false, replayOut, err
		}
	}
	if needPreview {
		preview, err := a.TeamTasks.GraphRepair(ctx, c, q.Key, previewReq, false)
		if err != nil {
			return pre, false, replayOut, err
		}
		pre.preview = &preview
	}
	if needReconcile {
		receipt, err := a.TeamTasks.GraphReceipt(ctx, c, reconcileTarget, reconcileApprover, nativeGraphKey(issueID, reconcileKey))
		if err != nil {
			return pre, false, replayOut, err
		}
		pre.receipt, pre.hasReceipt, pre.reconciled = receipt, true, reconcileKey
	}
	return pre, false, replayOut, nil
}

func (a *Projects) IssueTeamAction(ctx context.Context, c ports.Caller, q ports.IssueTeamAction) (out ports.IssueWorkflow, err error) {
	if q.Action == "adopt" || q.Action == "advance" || q.Template != nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if !slices.Contains([]string{"handoff", "propose_repair", "apply_repair", "cancel_repair", "reconcile_repair"}, q.Action) ||
		!validText(q.Reason, 4096, true) {
		return out, api(ports.ErrUsage)
	}
	if q.Repair != nil && q.Repair.Review != nil {
		repair := *q.Repair
		repair.Reason = q.Reason
		if q.Action != "propose_repair" || !contract.ValidAttemptReview(repair) {
			return out, api(ports.ErrUsage)
		}
	}
	if q.Action == "apply_repair" {
		out, err = a.applyIssueRepair(ctx, c, q)
	} else {
		out, err = a.recordIssueTeamAction(ctx, c, q)
	}
	if err != nil {
		return ports.IssueWorkflow{}, err
	}
	visible, err := a.projectIssueWorkflow(ctx, c, q.Issue, &out)
	if err != nil {
		return ports.IssueWorkflow{}, err
	}
	return *visible, nil
}

func (a *Projects) recordIssueTeamAction(ctx context.Context, c ports.Caller, q ports.IssueTeamAction) (out ports.IssueWorkflow, err error) {
	writeIssue := a.issueWriter(q.Issue, c.Principal)
	write := func(ctx context.Context, fn func(ports.ProjectWriteTx) error) error {
		return writeIssue(ctx, q.Action == "reconcile_repair", fn)
	}
	var pre prefetchedTeam
	if q.Action == "propose_repair" || q.Action == "reconcile_repair" {
		var replayed bool
		pre, replayed, out, err = a.prefetchTeamAction(ctx, write, c, q)
		if err != nil || replayed {
			return out, err
		}
	}
	err = write(ctx, func(tx ports.ProjectWriteTx) error {
		person, err := a.principal(tx, c)
		if err != nil {
			return err
		}
		if person.Kind != ports.HumanPrincipal {
			return api(ports.ErrForbidden)
		}
		out, err = changeIssue(a, tx, c, q.IssueMutation, ports.IssueWrite, "team."+q.Action, q, func(i *ports.Issue, event *ports.IssueEvent) (ports.IssueWorkflow, error) {
			flow, err := tx.Workflow(i.ID)
			if err != nil {
				return out, err
			}
			prior := i.Assignee
			if q.Action != "reconcile_repair" {
				if flow == nil && q.Action == "propose_repair" {
					flow = &ports.IssueWorkflow{Stage: i.Stage, Assignee: i.Assignee}
				}
				if flow == nil {
					return out, api(ports.ErrNotFound)
				}
				if err := a.changeIssueTaskRepair(tx, c, i, flow, q, pre); err != nil {
					return out, err
				}
			} else {
				if flow == nil {
					return out, api(ports.ErrUsage)
				}
				if err := a.reconcileIssueRepair(ctx, tx, c, i, flow, pre); err != nil {
					return out, err
				}
			}
			event.From, event.To, event.Reason, event.Fields = prior, i.Assignee, q.Reason, []string{"workflow"}
			if q.Action == "handoff" {
				event.Fields = append(event.Fields, "assignee")
			}
			event.Evidence, event.Repair = flow.Evidence, flow.Repair
			return *flow, tx.PutWorkflow(i.ID, *flow)
		})
		return err
	})
	return out, err
}

func (a *Projects) changeIssueTaskRepair(tx ports.ProjectReadTx, c ports.Caller, issue *ports.Issue, flow *ports.IssueWorkflow,
	q ports.IssueTeamAction, pre prefetchedTeam) error {
	role, err := tx.ProjectRole(issue.Project, c.Principal)
	if err != nil {
		return err
	}
	switch q.Action {
	case "propose_repair":
		if q.Repair == nil || issue.Stage == ports.IssueArchived {
			return api(ports.ErrUsage)
		}
		if flow.Repair.Pending() {
			return api(ports.ErrBusy)
		}
		return a.proposeTeamRepair(tx, c, issue, flow, q, pre)
	case "cancel_repair":
		if !flow.Repair.Pending() || flow.Repair.ApplyKey != "" {
			return api(ports.ErrNotResumable)
		}
		if role != ports.ProjectAdmin && c.Principal != flow.Repair.Actor {
			return api(ports.ErrForbidden)
		}
		flow.Repair.Cancelled, flow.Blocked = true, ""
	case "handoff":
		if issue.Stage == ports.IssueArchived || q.To == "" {
			return api(ports.ErrUsage)
		}
		if role != ports.ProjectAdmin && c.Principal != issue.Assignee {
			return api(ports.ErrForbidden)
		}
		active, err := activeTeamMember(tx, issue.Project, q.To, true)
		if err != nil {
			return err
		}
		if !active {
			return api(ports.ErrForbidden)
		}
		issue.Assignee, flow.Assignee = q.To, q.To
	default:
		return api(ports.ErrUsage)
	}
	return nil
}

func (a *Projects) proposeTeamRepair(tx ports.ProjectReadTx, c ports.Caller, i *ports.Issue, flow *ports.IssueWorkflow,
	q ports.IssueTeamAction, pre prefetchedTeam) error {
	request := *q.Repair
	request.Reason = q.Reason
	if err := a.requirePrimaryTeamLink(tx, i.ID, request.Target.TaskID); err != nil {
		return err
	}
	if pre.facts == nil || !sameTeamTarget(pre.factsTarget, request.Target) {
		return api(ports.ErrStaleRequest)
	}
	if request.Target.ChildTaskID == nil {
		facts := pre.facts
		if facts.Stopped {
			return api(ports.ErrStopped)
		}
		if facts.State != "blocked" || facts.Run == nil || !contract.ValidProduct(facts.Product) ||
			request.RepairChild != "" || request.Expected != 0 || request.Epoch != 0 || request.Generation != 0 ||
			request.Criterion != "" && !slices.Contains(facts.Criteria, request.Criterion) {
			return api(ports.ErrNotResumable)
		}
		if request.Product != facts.Product || request.Run == nil || *request.Run != *facts.Run {
			return api(ports.ErrProductChanged)
		}
		flow.Repair = &ports.IssueRepair{Actor: c.Principal, Key: q.Key, Request: request, Standalone: true}
		flow.Blocked = "repair_pending"
		return nil
	}
	if pre.preview == nil {
		return api(ports.ErrStaleRequest)
	}
	preview := *pre.preview
	request.Impact = preview.Impact
	flow.Repair = &ports.IssueRepair{Actor: c.Principal, Key: q.Key, Request: request, Preview: preview}
	flow.Blocked = "repair_pending"
	return nil
}

func (a *Projects) applyIssueRepair(ctx context.Context, c ports.Caller, q ports.IssueTeamAction) (out ports.IssueWorkflow, err error) {
	if a.TeamTasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	// Phase 1: persist approval and stable native key before crossing the DB boundary.
	write := a.issueWriter(q.Issue, c.Principal)
	err = write(ctx, false, func(tx ports.ProjectWriteTx) error {
		p, err := a.principal(tx, c)
		if err != nil {
			return err
		}
		if p.Kind != ports.HumanPrincipal {
			return api(ports.ErrForbidden)
		}
		out, err = changeIssue(a, tx, c, q.IssueMutation, ports.IssueWrite, "team.repair_approved", q, func(i *ports.Issue, e *ports.IssueEvent) (ports.IssueWorkflow, error) {
			flow, err := tx.Workflow(i.ID)
			if err != nil {
				return out, err
			}
			if flow == nil || !flow.Repair.Pending() || flow.Repair.ApplyKey != "" {
				return out, api(ports.ErrBusy)
			}
			link, err := tx.PrimaryLink(a.Repository.Control(), flow.Repair.Request.Target.TaskID)
			if err != nil {
				return out, err
			}
			if link.Issue != i.ID || link.Owner != c.Principal {
				return out, api(ports.ErrForbidden)
			}
			flow.Repair.ApplyKey, flow.Repair.Approver, flow.Repair.ApprovalOrigin = q.Key, c.Principal, c.Origin
			flow.Repair.ApplyExpected, flow.Repair.ApplyReason = q.Expected, q.Reason
			flow.Blocked = "repair_awaiting_receipt"
			e.Reason, e.Repair, e.Fields = q.Reason, flow.Repair, []string{"workflow"}
			return *flow, tx.PutWorkflow(i.ID, *flow)
		})
		return err
	})
	if err != nil {
		return out, err
	}
	if out.Repair != nil && out.Repair.Standalone {
		return a.resumeStandaloneRepair(ctx, c, q, out, write)
	}
	// Phase 2a: verify the durable intent under DispatchWrite and release the
	// collaboration write lock before calling the native task engine.
	var (
		nativeFailure ports.ErrorCode
		settled       bool
		issueID       ports.IssueID
		repairReq     ports.GraphRepair
	)
	err = write(ctx, true, func(tx ports.ProjectWriteTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, q.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		issue := visible.Issue
		flow, err := tx.Workflow(issue.ID)
		if err != nil {
			return err
		}
		if flow == nil || flow.Repair == nil || flow.Repair.ApplyKey != q.Key || flow.Repair.Approver != c.Principal {
			return api(ports.ErrStaleRequest)
		}
		out = *flow
		if flow.Repair.Receipt != nil {
			settled = true
			return nil
		}
		if flow.Repair.Cancelled {
			settled = true
			nativeFailure = flow.Repair.Failure
			if nativeFailure == "" {
				nativeFailure = ports.ErrNotResumable
			}
			return nil
		}
		if err = a.requirePrimaryTeamLink(tx, issue.ID, flow.Repair.Request.Target.TaskID); err != nil {
			return err
		}
		issueID, repairReq = issue.ID, flow.Repair.Request
		return nil
	})
	if err != nil {
		return out, err
	}
	if settled {
		if nativeFailure != "" {
			return out, api(nativeFailure)
		}
		return out, nil
	}
	// Phase 2b: execute idempotent native graph repair outside any collaboration DB lock.
	receipt, graphErr := a.TeamTasks.GraphRepair(ctx, c, nativeGraphKey(issueID, q.Key), repairReq, true)
	if graphErr != nil && !isCode(graphErr, ports.ErrStaleRequest) && !isCode(graphErr, ports.ErrStopped) && !isCode(graphErr, ports.ErrTaskIDCollision) {
		return out, graphErr
	}
	// Phase 2c: settle receipt or terminal native rejection in a short write transaction.
	settleCtx := ctx
	var cancel context.CancelFunc
	if graphErr == nil {
		settleCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	err = write(settleCtx, true, func(tx ports.ProjectWriteTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, q.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		issue := visible.Issue
		flow, err := tx.Workflow(issue.ID)
		if err != nil {
			return err
		}
		if flow == nil || flow.Repair == nil || flow.Repair.ApplyKey != q.Key || flow.Repair.Approver != c.Principal {
			return api(ports.ErrStaleRequest)
		}
		out = *flow
		if flow.Repair.Receipt != nil {
			return nil
		}
		if flow.Repair.Cancelled {
			nativeFailure = flow.Repair.Failure
			if nativeFailure == "" {
				nativeFailure = ports.ErrNotResumable
			}
			return nil
		}
		event := ports.IssueEvent{Issue: issue.ID, Actor: c.Principal, At: time.Now().UTC(), Reason: q.Reason, From: issue.Assignee, Fields: []string{"workflow", "stage", "assignee"}}
		if graphErr != nil {
			nativeFailure = dispatchErrorCode(graphErr)
			flow.Repair.Cancelled, flow.Repair.Failure = true, nativeFailure
			flow.Blocked, event.Kind = "repair_stale", "team.repair_stale"
		} else {
			flow.Blocked, flow.Repair.Receipt = "", &receipt
			event.Kind = "team.repair_applied"
		}
		issue.Revision++
		event.Revision, event.To, event.Repair = issue.Revision, issue.Assignee, flow.Repair
		if err = tx.PutWorkflow(issue.ID, *flow); err != nil {
			return err
		}
		if err = tx.UpdateIssue(issue, issue.Revision-1); err != nil {
			return err
		}
		out = *flow
		return tx.AppendEvent(event)
	})
	if err == nil && nativeFailure != "" {
		err = api(nativeFailure)
	}
	return out, err
}

func (a *Projects) resumeStandaloneRepair(ctx context.Context, c ports.Caller, q ports.IssueTeamAction, out ports.IssueWorkflow,
	write func(context.Context, bool, func(ports.ProjectWriteTx) error) error) (ports.IssueWorkflow, error) {
	native, ok := a.TeamTasks.(ports.StandaloneTeamRepair)
	if !ok {
		return out, api(ports.ErrUnsupportedCapability)
	}
	err := write(ctx, false, func(tx ports.ProjectWriteTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, q.Issue, ports.IssueWrite)
		if err != nil {
			return err
		}
		issue := visible.Issue
		flow, err := tx.Workflow(issue.ID)
		if err != nil {
			return err
		}
		if flow == nil || flow.Repair == nil || !flow.Repair.Standalone ||
			flow.Repair.ApplyKey != q.Key || flow.Repair.Approver != c.Principal {
			return api(ports.ErrStaleRequest)
		}
		out = *flow
		if !flow.Repair.Pending() {
			return nil
		}
		if err := a.requirePrimaryTeamLink(tx, issue.ID, flow.Repair.Request.Target.TaskID); err != nil {
			return err
		}
		// The write fence serializes issuance with revocation and read-only
		// reconciliation. The native ledgers retain effects on a lost commit.
		result, effectErr := native.ResumeTeamRepair(ctx, c, nativeGraphKey(q.Issue, q.Key), flow.Repair.Request)
		code := dispatchErrorCode(effectErr)
		if effectErr != nil && code != ports.ErrProductChanged && code != ports.ErrStaleRequest &&
			code != ports.ErrStopped && code != ports.ErrNotResumable {
			return effectErr
		}
		event := ports.IssueEvent{Issue: issue.ID, Actor: c.Principal, At: time.Now().UTC(), Reason: q.Reason,
			From: issue.Assignee, Fields: []string{"workflow", "stage", "assignee"}}
		flow.Repair.StoredInput = result.InputRevision
		if effectErr != nil {
			flow.Repair.Cancelled, flow.Repair.Failure = true, code
			flow.Blocked, event.Kind = "repair_stale", "team.repair_stale"
		} else {
			flow.Blocked, flow.Repair.Resume, event.Kind = "", &result, "team.repair_applied"
		}
		issue.Revision++
		event.Revision, event.To, event.Repair = issue.Revision, issue.Assignee, flow.Repair
		if err := tx.PutWorkflow(issue.ID, *flow); err != nil {
			return err
		}
		if err := tx.UpdateIssue(issue, issue.Revision-1); err != nil {
			return err
		}
		out = *flow
		return tx.AppendEvent(event)
	})
	if err == nil && out.Repair.Cancelled {
		err = api(out.Repair.Failure)
	}
	return out, err
}

func nativeGraphKey(issue ports.IssueID, key ports.RequestKey) ports.RequestKey {
	return ports.RequestKey("graph-" + string(contract.SHA256([]byte(string(issue)+"/"+string(key)))))
}

func (a *Projects) reconcileIssueRepair(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, i *ports.Issue, flow *ports.IssueWorkflow, pre prefetchedTeam) error {
	if err := a.projectRole(tx, c, i.Project, ports.IssueAdmin); err != nil {
		return err
	}
	repair := flow.Repair
	if !repair.AwaitingReceipt() {
		return api(ports.ErrNotResumable)
	}
	if a.TeamTasks == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	if err := a.requirePrimaryTeamLink(tx, i.ID, repair.Request.Target.TaskID); err != nil {
		return err
	}
	key := nativeGraphKey(i.ID, repair.ApplyKey)
	if repair.Standalone {
		native, ok := a.TeamTasks.(ports.StandaloneTeamRepairLookup)
		if !ok {
			return api(ports.ErrUnsupportedCapability)
		}
		actor := c
		actor.Principal = repair.Approver
		if repair.ApprovalOrigin != "" {
			actor.Origin = repair.ApprovalOrigin
		}
		result, admitted, err := native.LookupTeamRepair(ctx, actor, key, repair.Request)
		if err != nil {
			return err
		}
		repair.StoredInput = result.InputRevision
		if !admitted {
			repair.Cancelled, repair.Failure, flow.Blocked = true, ports.ErrNotResumable, ""
			return nil
		}
		flow.Blocked, repair.Resume = "", &result
		return nil
	}
	if !pre.hasReceipt || pre.reconciled != repair.ApplyKey {
		return api(ports.ErrStaleRequest)
	}
	if pre.receipt == nil {
		repair.Cancelled, flow.Blocked = true, ""
		return nil
	}
	flow.Blocked, repair.Receipt = "", pre.receipt
	return nil
}

func (a *Projects) IssueTeamEvidence(ctx context.Context, c ports.Caller, id ports.IssueID, target ports.TeamTaskTarget) (out ports.TeamTaskFacts, err error) {
	if a.TeamTasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, id, ports.IssueWrite)
		if err != nil {
			return err
		}
		return a.requirePrimaryTeamLink(tx, visible.Issue.ID, target.TaskID)
	})
	if err != nil {
		return out, err
	}
	return a.TeamTasks.TeamFacts(ctx, c, target)
}

func (a *Projects) teamEvidenceVisible(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, id ports.IssueID, target ports.TeamTaskTarget) (bool, error) {
	if a.Tasks == nil {
		return false, nil
	}
	if err := a.requirePrimaryTeamLink(tx, id, target.TaskID); err != nil {
		if accessDenied(err) {
			return false, nil
		}
		return false, err
	}
	_, err := a.Tasks.AuthorizeTask(ctx, c, ports.TaskTarget(target), ports.OpStatus)
	if accessDenied(err) {
		return false, nil
	}
	return err == nil, err
}
