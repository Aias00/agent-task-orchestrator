package application

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func validateTeamTemplate(tx ports.ProjectReadTx, p ports.ProjectID, template ports.TeamTemplate) error {
	if template.Squad.Revision < 1 || len(template.Stages) < 2 || len(template.Stages) > 5 || template.Stages[len(template.Stages)-1].Stage != ports.IssueArchived {
		return api(ports.ErrUsage)
	}
	squad, err := teamResource[ports.SquadConfig](tx, p, ports.TeamSquad, template.Squad)
	if err != nil {
		return err
	}
	if template.Escalation != "" {
		if err = membersAllowed(tx, p, []ports.PrincipalID{template.Escalation}, true); err != nil {
			return err
		}
	}
	seen := map[ports.IssueStage]bool{}
	for _, stage := range template.Stages {
		if !issueStageValid(stage.Stage) || seen[stage.Stage] || stage.Member != "" && (!contract.ValidToken(stage.Member) && stage.Member != contract.FinalChild || stage.Gate == ports.GateHandoff) || stage.ReturnTo != "" && !seen[stage.ReturnTo] ||
			stage.Assignee != "" && !slices.Contains(squad.Members, stage.Assignee) ||
			!slices.Contains([]ports.TeamGate{ports.GateHandoff, ports.GateVerified, ports.GatePassed}, stage.Gate) {
			return api(ports.ErrUsage)
		}
		seen[stage.Stage] = true
	}
	return nil
}

func workflowTemplate(tx ports.ProjectReadTx, p ports.ProjectID, ref ports.TeamRef) (ports.TeamTemplate, ports.SquadConfig, error) {
	template, err := teamResource[ports.TeamTemplate](tx, p, ports.TeamWorkflow, ref)
	if err != nil {
		return template, ports.SquadConfig{}, err
	}
	squad, err := teamResource[ports.SquadConfig](tx, p, ports.TeamSquad, template.Squad)
	return template, squad, err
}

func workflowAssignee(tx ports.ProjectReadTx, p ports.ProjectID, preferred ports.PrincipalID, template ports.TeamTemplate, squad ports.SquadConfig) (ports.PrincipalID, error) {
	for _, id := range []ports.PrincipalID{preferred, squad.Leader, template.Escalation} {
		active, err := activeTeamMember(tx, p, id, true)
		if err != nil {
			return "", err
		}
		if active {
			return id, nil
		}
	}
	project, err := tx.Project(p)
	if err != nil {
		return "", err
	}
	workspace, err := tx.Workspace(project.Workspace)
	if err != nil {
		return "", err
	}
	active, err := activeTeamMember(tx, p, workspace.Owner, true)
	if !active || err != nil {
		return "", err
	}
	return workspace.Owner, nil
}

func setTeamStage(tx ports.ProjectReadTx, i *ports.Issue, flow *ports.IssueWorkflow, stage ports.TeamStage, template ports.TeamTemplate, squad ports.SquadConfig) error {
	who, err := workflowAssignee(tx, i.Project, stage.Assignee, template, squad)
	if err != nil {
		return err
	}
	flow.Stage, flow.Assignee, flow.Blocked = stage.Stage, who, ""
	flow.Visited = []ports.PrincipalID{who}
	if who == "" {
		flow.Blocked = "no_available_assignee"
	}
	i.Stage, i.Assignee = flow.Stage, flow.Assignee
	return nil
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
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, id, ports.IssueWrite)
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
			allowed, err := a.teamEvidenceVisible(ctx, tx, c, id, out.Repair.Request.Target)
			if err != nil {
				return err
			}
			if !allowed {
				out.Repair = nil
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
		if retained != nil {
			return nil
		}
		active, err := activeTeamMember(tx, visible.Issue.Project, out.Assignee, true)
		if err != nil {
			return err
		}
		if !active {
			template, squad, err := workflowTemplate(tx, visible.Issue.Project, out.Template)
			if err != nil {
				return err
			}
			out.Assignee, err = workflowAssignee(tx, visible.Issue.Project, "", template, squad)
			if err != nil {
				return err
			}
			if out.Blocked == "" {
				out.Blocked = "assignee_unavailable"
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out == nil || out.Evidence == nil {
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

func (a *Projects) issueTeamFacts(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, i ports.Issue, target ports.TeamTaskTarget) (ports.TeamTaskFacts, error) {
	var out ports.TeamTaskFacts
	if a.TeamTasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if err := a.requirePrimaryTeamLink(tx, i.ID, target.TaskID); err != nil {
		return out, err
	}
	return a.TeamTasks.TeamFacts(ctx, c, target)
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

func (a *Projects) IssueTeamAction(ctx context.Context, c ports.Caller, q ports.IssueTeamAction) (out ports.IssueWorkflow, err error) {
	if !slices.Contains([]string{"adopt", "handoff", "advance", "propose_repair", "apply_repair", "cancel_repair", "reconcile_repair"}, q.Action) ||
		!validText(q.Reason, 4096, q.Action != "adopt") {
		return out, api(ports.ErrUsage)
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
	write := a.Repository.Write
	if q.Action == "reconcile_repair" {
		write = a.Repository.DispatchWrite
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
			if flow == nil {
				if q.Action != "adopt" || q.Template == nil || q.Template.Revision < 1 {
					return out, api(ports.ErrUsage)
				}
				if err = a.projectRole(tx, c, i.Project, ports.IssueAdmin); err != nil {
					return out, err
				}
				flow = &ports.IssueWorkflow{Template: *q.Template}
				template, squad, err := workflowTemplate(tx, i.Project, flow.Template)
				if err != nil {
					return out, err
				}
				if i.Stage != ports.IssueTriage && i.Stage != template.Stages[0].Stage {
					return out, api(ports.ErrStaleRequest)
				}
				if err = setTeamStage(tx, i, flow, template.Stages[0], template, squad); err != nil {
					return out, err
				}
			} else if q.Action == "reconcile_repair" {
				if err = a.reconcileIssueRepair(ctx, tx, c, i, flow); err != nil {
					return out, err
				}
			} else if err = a.changeTeamWorkflow(ctx, tx, c, i, flow, q); err != nil {
				return out, err
			}
			event.From, event.To, event.Reason, event.Fields = prior, i.Assignee, q.Reason, []string{"workflow", "stage", "assignee"}
			event.Evidence, event.Repair = flow.Evidence, flow.Repair
			return *flow, tx.PutWorkflow(i.ID, *flow)
		})
		return err
	})
	return out, err
}

func (a *Projects) changeTeamWorkflow(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, i *ports.Issue, flow *ports.IssueWorkflow, q ports.IssueTeamAction) error {
	template, squad, err := workflowTemplate(tx, i.Project, flow.Template)
	if err != nil {
		return err
	}
	role, err := tx.ProjectRole(i.Project, c.Principal)
	if err != nil {
		return err
	}
	current, err := workflowAssignee(tx, i.Project, flow.Assignee, template, squad)
	if err != nil {
		return err
	}
	if c.Principal != current && c.Principal != squad.Leader && c.Principal != template.Escalation && role != ports.ProjectAdmin {
		return api(ports.ErrForbidden)
	}
	index := slices.IndexFunc(template.Stages, func(s ports.TeamStage) bool { return s.Stage == flow.Stage })
	if index < 0 {
		return api(ports.ErrStateCorrupt)
	}
	stage := template.Stages[index]
	pending := flow.Repair.Pending()
	if pending && q.Action != "cancel_repair" && q.Action != "handoff" {
		return api(ports.ErrBusy)
	}
	switch q.Action {
	case "handoff":
		if flow.Stage == ports.IssueArchived {
			return api(ports.ErrNotResumable)
		}
		if q.To != "" && !slices.Contains(squad.Members, q.To) {
			return api(ports.ErrForbidden)
		}
		active, err := activeTeamMember(tx, i.Project, q.To, true)
		if err != nil {
			return err
		}
		reroute := flow.Blocked != "" && (c.Principal == squad.Leader || c.Principal == template.Escalation || role == ports.ProjectAdmin)
		flow.Blocked = ""
		switch {
		case q.To != "" && active && (reroute || !slices.Contains(flow.Visited, q.To)):
			flow.Assignee = q.To
			if reroute {
				flow.Visited = []ports.PrincipalID{c.Principal}
			}
			flow.Visited = append(flow.Visited, q.To)
		default:
			flow.Assignee, err = workflowAssignee(tx, i.Project, "", template, squad)
			if err != nil {
				return err
			}
			if q.To != "" && active {
				flow.Blocked = "handoff_loop"
			} else if q.To != "" || flow.Assignee != squad.Leader {
				flow.Blocked = "assignee_unavailable"
			}
		}
		i.Assignee = flow.Assignee
		if pending {
			flow.Blocked = "repair_pending"
		}
	case "advance":
		if index+1 >= len(template.Stages) {
			return api(ports.ErrNotResumable)
		}
		if stage.Gate != ports.GateHandoff {
			if q.Target == nil || q.Product == "" {
				return api(ports.ErrUsage)
			}
			facts, err := a.issueTeamFacts(ctx, tx, c, *i, *q.Target)
			if err != nil {
				return err
			}
			if facts.Child != stage.Member || facts.Product != q.Product || facts.Run == nil || facts.Stopped ||
				facts.State != "passed" && (stage.Gate != ports.GateVerified || facts.State != "awaiting_acceptance") {
				return api(ports.ErrChecksRequired)
			}
			flow.Evidence = &facts
		} else if flow.Evidence != nil {
			facts, err := a.issueTeamFacts(ctx, tx, c, *i, flow.Evidence.Target)
			if err != nil {
				return err
			}
			if !sameTeamProduct(*flow.Evidence, facts) {
				return api(ports.ErrProductChanged)
			}
		}
		return setTeamStage(tx, i, flow, template.Stages[index+1], template, squad)
	case "propose_repair":
		if stage.ReturnTo == "" || q.Repair == nil {
			return api(ports.ErrUsage)
		}
		request := *q.Repair
		request.Reason = q.Reason
		facts, err := a.issueTeamFacts(ctx, tx, c, *i, request.Target)
		if err != nil {
			return err
		}
		if request.Target.ChildTaskID == nil {
			if facts.Stopped {
				return api(ports.ErrStopped)
			}
			if facts.State != "blocked" || facts.Run == nil || facts.Product == "" ||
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
		preview, err := a.TeamTasks.GraphRepair(ctx, c, q.Key, request, false)
		if err != nil {
			return err
		}
		request.Impact = preview.Impact
		flow.Repair = &ports.IssueRepair{Actor: c.Principal, Key: q.Key, Request: request, Preview: preview}
		flow.Blocked = "repair_pending"
	case "cancel_repair":
		if !pending || flow.Repair.ApplyKey != "" {
			return api(ports.ErrNotResumable)
		}
		flow.Repair.Cancelled, flow.Blocked = true, ""
	default:
		return api(ports.ErrUsage)
	}
	return nil
}

func (a *Projects) returnRevokedWorkflows(tx ports.ProjectWriteTx, actor ports.PrincipalID, p ports.ProjectID, revoked ports.PrincipalID) error {
	ids, err := tx.AssignedWorkflows(p, revoked)
	if err != nil {
		return err
	}
	for _, id := range ids {
		i, err := tx.IssueRecord(id)
		if err != nil {
			return err
		}
		flow, err := tx.Workflow(id)
		if err != nil {
			return err
		}
		if flow == nil {
			return api(ports.ErrStateCorrupt)
		}
		template, squad, err := workflowTemplate(tx, p, flow.Template)
		if err != nil {
			return err
		}
		flow.Assignee, err = workflowAssignee(tx, p, "", template, squad)
		if err != nil {
			return err
		}
		flow.Blocked = "assignee_revoked"
		i.Assignee = flow.Assignee
		start := i.Revision
		i.Revision++
		if err = tx.PutWorkflow(id, *flow); err != nil {
			return err
		}
		if err = tx.UpdateIssue(i, start); err != nil {
			return err
		}
		if err = tx.AppendEvent(ports.IssueEvent{Issue: id, Revision: i.Revision, Actor: actor, At: time.Now().UTC(), Kind: "team.assignee_revoked", From: revoked, To: i.Assignee, Fields: []string{"assignee", "workflow"}}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Projects) applyIssueRepair(ctx context.Context, c ports.Caller, q ports.IssueTeamAction) (out ports.IssueWorkflow, err error) {
	if a.TeamTasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	// The saved approval carries a stable native key across a lost response.
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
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
			if flow == nil || flow.Repair == nil || flow.Repair.Cancelled || flow.Repair.Receipt != nil || flow.Repair.Resume != nil || flow.Repair.ApplyKey != "" {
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
		return a.resumeStandaloneRepair(ctx, c, q, out)
	}
	// The approval persists before crossing the database boundary. The
	// collaboration write fence holds through issuance so it serializes
	// with revocation or cancellation. Native receipts handle torn commits.
	var nativeFailure ports.ErrorCode
	err = a.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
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
		if err = a.requirePrimaryTeamLink(tx, issue.ID, flow.Repair.Request.Target.TaskID); err != nil {
			return err
		}
		receipt, graphErr := a.TeamTasks.GraphRepair(ctx, c, nativeGraphKey(issue.ID, q.Key), flow.Repair.Request, true)
		event := ports.IssueEvent{Issue: issue.ID, Actor: c.Principal, At: time.Now().UTC(), Reason: q.Reason, From: issue.Assignee, Fields: []string{"workflow", "stage", "assignee"}}
		if graphErr != nil {
			if !isCode(graphErr, ports.ErrStaleRequest) && !isCode(graphErr, ports.ErrStopped) && !isCode(graphErr, ports.ErrTaskIDCollision) {
				return graphErr
			}
			nativeFailure = dispatchErrorCode(graphErr)
			flow.Repair.Cancelled, flow.Repair.Failure = true, nativeFailure
			flow.Blocked, event.Kind = "repair_stale", "team.repair_stale"
		} else {
			if err = settleTeamRepair(tx, &issue, flow, receipt); err != nil {
				return err
			}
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

func (a *Projects) resumeStandaloneRepair(ctx context.Context, c ports.Caller, q ports.IssueTeamAction, out ports.IssueWorkflow) (ports.IssueWorkflow, error) {
	native, ok := a.TeamTasks.(ports.StandaloneTeamRepair)
	if !ok {
		return out, api(ports.ErrUnsupportedCapability)
	}
	err := a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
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
			if err := returnTeamRepair(tx, &issue, flow); err != nil {
				return err
			}
			flow.Repair.Resume, event.Kind = &result, "team.repair_applied"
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

func settleTeamRepair(tx ports.ProjectReadTx, issue *ports.Issue, flow *ports.IssueWorkflow, receipt ports.GraphReceipt) error {
	if err := returnTeamRepair(tx, issue, flow); err != nil {
		return err
	}
	flow.Repair.Receipt = &receipt
	return nil
}

func returnTeamRepair(tx ports.ProjectReadTx, issue *ports.Issue, flow *ports.IssueWorkflow) error {
	template, squad, err := workflowTemplate(tx, issue.Project, flow.Template)
	if err != nil {
		return err
	}
	from := slices.IndexFunc(template.Stages, func(s ports.TeamStage) bool { return s.Stage == flow.Stage })
	if from < 0 {
		return api(ports.ErrStateCorrupt)
	}
	to := slices.IndexFunc(template.Stages, func(s ports.TeamStage) bool { return s.Stage == template.Stages[from].ReturnTo })
	if to < 0 {
		return api(ports.ErrStateCorrupt)
	}
	if err = setTeamStage(tx, issue, flow, template.Stages[to], template, squad); err != nil {
		return err
	}
	flow.Evidence = nil
	return nil
}

func (a *Projects) reconcileIssueRepair(ctx context.Context, tx ports.ProjectReadTx, c ports.Caller, i *ports.Issue, flow *ports.IssueWorkflow) error {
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
		if err := returnTeamRepair(tx, i, flow); err != nil {
			return err
		}
		repair.Resume = &result
		return nil
	}
	receipt, err := a.TeamTasks.GraphReceipt(ctx, c, repair.Request.Target, repair.Approver, key)
	if err != nil {
		return err
	}
	if receipt == nil {
		repair.Cancelled, flow.Blocked = true, ""
		return nil
	}
	return settleTeamRepair(tx, i, flow, *receipt)
}

func (a *Projects) IssueTeamEvidence(ctx context.Context, c ports.Caller, id ports.IssueID, target ports.TeamTaskTarget) (out ports.TeamTaskFacts, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, c, id, ports.IssueWrite)
		if err != nil {
			return err
		}
		out, err = a.issueTeamFacts(ctx, tx, c, visible.Issue, target)
		return err
	})
	return out, err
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
