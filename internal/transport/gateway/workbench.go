package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/ingress"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

type issueChange struct {
	ID       ports.IssueID    `json:"issue_id"`
	Key      ports.RequestKey `json:"request_id"`
	Revision ports.Revision   `json:"revision"`
	Patch    ports.IssuePatch `json:"patch"`
}

func (m issueChange) mutation() ports.IssueMutation {
	return ports.IssueMutation{Issue: m.ID, Key: m.Key, Expected: m.Revision}
}

type workbenchArgs struct {
	issueChange
	ports.ExternalDelivery
	Expected     *ports.Revision       `json:"expected_revision"`
	Agents       []ports.TeamPlacement `json:"agents"`
	Plan         *ports.DispatchPlan   `json:"plan"`
	Continuation *ports.Continuation   `json:"continuation"`
	Name         string                `json:"name"`
	Title        string                `json:"title"`
	Objective    string                `json:"objective"`
	Workspace    ports.WorkspaceID     `json:"workspace_id"`
	Project      ports.ProjectID       `json:"project_id"`
	Repos        []ports.RepoAlias     `json:"repositories"`
	Principal    ports.PrincipalID     `json:"principal"`
	Role         ports.ProjectRole     `json:"role"`
	Active       *bool                 `json:"active"`
	Assignee     ports.PrincipalID     `json:"assignee"`
	Reason       string                `json:"reason"`
	Stage        ports.IssueStage      `json:"stage"`
	Search       string                `json:"search"`
	Items        []issueChange         `json:"items"`
	Text         string                `json:"text"`
	Mentions     []ports.PrincipalID   `json:"mentions"`
	Attachments  []ports.Attachment    `json:"attachments"`
	Attachment   string                `json:"attachment_id"`
	Related      ports.IssueID         `json:"related_issue_id"`
	Root         ports.TaskID          `json:"root_task_id"`
	Task         ports.TaskID          `json:"task_id"`
	Child        *ports.TaskID         `json:"child_task_id"`
	Purpose      string                `json:"purpose"`
	Primary      bool                  `json:"primary"`
	Share        bool                  `json:"share"`
	Repo         ports.RepoAlias       `json:"repo"`
	Node         *ports.NodeID         `json:"node"`
	Spec         json.RawMessage       `json:"spec"`
	Dispatch     ports.DispatchID      `json:"dispatch_id"`
	Operation    ports.Operation       `json:"operation"`
	PreviewMode  string                `json:"preview_mode"`
	PreviewCache string                `json:"preview_cache"`
	Left         string                `json:"left"`
	Right        string                `json:"right"`
	BaseOID      string                `json:"base_oid"`
	Section      ports.EvidenceSection `json:"section"`
	Agent        string                `json:"agent"`
	Run          ports.RunID           `json:"run_id"`
	Attempt      *int64                `json:"attempt"`
	Arguments    json.RawMessage       `json:"arguments"`
	Draft        ports.Draft           `json:"draft"`
	DraftID      string                `json:"draft_id"`
	Selected     []string              `json:"selected"`
	Launch       bool                  `json:"dispatch"`
	Template     ports.IssueTemplate   `json:"template"`
	View         ports.SavedIssueView  `json:"view"`
	Kind         string                `json:"kind"`
	Until        time.Time             `json:"until"`
	Cursor       string                `json:"cursor"`
	Limit        int                   `json:"limit"`
	Snoozed      bool                  `json:"include_snoozed"`
}

func (g *Gateway) workbench(ctx context.Context, c ports.Caller, op ports.Operation, fields string, args map[string]any) envelope.Result {
	if !g.Backend.WorkbenchConfigured() {
		return envelope.Fail(ports.ErrUnsupportedCapability, "", nil)
	}
	if !allowsPrincipal(ctx, c, true, op) {
		return envelope.Fail(ports.ErrForbidden, "", nil)
	}
	if g.Backend.Authorizer != nil {
		if _, err := g.Backend.Authorizer.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op}); err != nil {
			return envelope.FromError(err)
		}
	}
	allowed := " " + fields + " "
	normalized := make(map[string]any, len(args))
	for name, value := range args {
		if !strings.Contains(allowed, " "+name+" ") || strings.ContainsRune(name, ' ') || name == "" || value == nil {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		if s, ok := value.(string); ok {
			switch name {
			case "preview_mode", "preview_cache", "left", "right", "base_oid":
				if s == "" || args["section"] != string(ports.EvidenceMergePreview) {
					return envelope.Fail(ports.ErrUsage, "", nil)
				}
			case "run_id":
				if s == "" && args["section"] == string(ports.EvidenceStallDiagnosis) {
					return envelope.Fail(ports.ErrUsage, "", nil)
				}
			case "limit", "attempt":
				n, err := strconv.Atoi(s)
				if err != nil || n < 1 || name == "limit" && n > 200 {
					return envelope.Fail(ports.ErrUsage, "", nil)
				}
				value = n
			case "include_snoozed":
				v, err := strconv.ParseBool(s)
				if err != nil {
					return envelope.Fail(ports.ErrUsage, "", nil)
				}
				value = v
			}
		}
		normalized[name] = value
	}
	var q workbenchArgs
	if !decodeArguments(normalized, &q) || len(q.Cursor) > 128 || q.Limit < 0 || q.Limit > 200 ||
		catalog.RequiresRequestKey(op) && !contract.ValidRequestKey(string(q.Key)) {
		return envelope.Fail(ports.ErrUsage, "", nil)
	}
	if q.Section == ports.EvidenceStallDiagnosis || q.Section == ports.EvidenceMergePreview {
		if op != catalog.IssueTaskRead || q.Operation != ports.OpEvidence {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		for name := range normalized {
			switch name {
			case "issue_id", "root_task_id", "child_task_id", "operation", "section":
			case "run_id":
				if q.Section != ports.EvidenceStallDiagnosis {
					return envelope.Fail(ports.ErrUsage, "", nil)
				}
			case "preview_mode", "preview_cache", "left", "right", "base_oid":
				if q.Section != ports.EvidenceMergePreview {
					return envelope.Fail(ports.ErrUsage, "", nil)
				}
			default:
				return envelope.Fail(ports.ErrUsage, "", nil)
			}
		}
	}
	if q.Expected != nil {
		if _, duplicate := normalized["revision"]; duplicate {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		q.Revision = *q.Expected
	}
	if op == catalog.IssueLink && q.Root != "" {
		if _, duplicate := normalized["task_id"]; duplicate {
			return envelope.Fail(ports.ErrUsage, "", nil)
		}
		q.Task = q.Root
	}
	if catalog.LocalOperations[op].Mutation && ingress.Unavailable(ctx) {
		return envelope.Fail(ports.ErrBusy, "", nil)
	}
	data, err := g.dispatchWorkbench(ctx, c, op, q)
	if err != nil {
		return workbenchError(err)
	}
	if res, ok := data.(envelope.Result); ok {
		return res
	}
	return marshalData(data)
}

func workbenchError(err error) envelope.Result {
	var conflict *ports.IssueConflict
	var draft *application.DraftConflict
	result := envelope.FromError(err)
	switch {
	case errors.As(err, &conflict):
		result.Error.Message = "The issue revision changed."
		result.Data, _ = json.Marshal(map[string]any{"current": conflict.Current, "changed_fields": conflict.Fields})
	case errors.As(err, &draft):
		result.Error.Message = "The draft revision changed."
		result.Data, _ = json.Marshal(map[string]any{"current": draft.Current, "changed_fields": draft.Fields})
	}
	return result
}

func (g *Gateway) dispatchWorkbench(ctx context.Context, c ports.Caller, op ports.Operation, q workbenchArgs) (any, error) {
	commands := g.Backend.ProjectCommands
	queries := g.Backend.ProjectQueries
	workbench := g.Backend.Workbench
	automation := g.Backend.Automation
	switch op {
	case catalog.WorkspaceList:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.Workspaces(ctx, c)
	case catalog.WorkspaceCreate:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.CreateWorkspace(ctx, c, q.Key, q.Name)
	case catalog.ProjectList:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.Projects(ctx, c, q.Workspace)
	case catalog.ProjectCreate:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.CreateProject(ctx, c, q.Key, q.Workspace, q.Name, q.Repos)
	case catalog.ProjectMembers:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.ProjectMembers(ctx, c, q.Project)
	case catalog.ProjectMember:
		if q.Active == nil {
			break
		}
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.SetProjectMember(ctx, c, q.Key, ports.ProjectMembership{Project: q.Project, Principal: q.Principal, Role: q.Role, Active: *q.Active})
	case catalog.ProjectInsights, catalog.IssueInsights:
		return g.insights(ctx, c, q)
	case catalog.IssueFind:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.FindIssues(ctx, c, ports.FindIssues{Project: q.Project, Search: q.Search, Stage: q.Stage, Assignee: q.Assignee, Cursor: q.Cursor, Limit: q.Limit})
	case catalog.IssueGet:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.AuthorizeIssue(ctx, c, q.ID, ports.IssueRead)
	case catalog.IssueCreate:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.CreateIssue(ctx, c, ports.CreateIssue{Key: q.Key, Project: q.Project, Title: q.Title, Objective: q.Objective})
	case catalog.IssueUpdate:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.UpdateIssue(ctx, c, q.mutation(), q.Patch)
	case catalog.IssueBatch:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		if len(q.Items) == 0 || len(q.Items) > 100 {
			break
		}
		out := make([]envelope.Result, 0, len(q.Items))
		for _, item := range q.Items {
			issue, err := commands.UpdateIssue(ctx, c, item.mutation(), item.Patch)
			if err != nil {
				out = append(out, workbenchError(err))
			} else {
				out = append(out, marshalData(issue))
			}
		}
		return out, nil
	case catalog.IssueAssign:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.AssignIssue(ctx, c, q.mutation(), q.Principal, q.Reason)
	case catalog.IssueShare:
		if q.Active == nil {
			break
		}
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.ShareIssue(ctx, c, q.mutation(), q.Principal, *q.Active)
	case catalog.IssueComment:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.Comment(ctx, c, q.mutation(), ports.IssueComment{Text: q.Text, Mentions: q.Mentions, Attachments: q.Attachments})
	case catalog.IssueDelivery:
		if automation == nil {
			return nil, missing("ProjectAutomationService")
		}
		return automation.RecordIssueDelivery(ctx, c, q.mutation(), q.Task, q.ExternalDelivery)
	case catalog.IssueAttachment:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.Attachment(ctx, c, q.ID, q.Attachment)
	case catalog.IssueRelate:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.RelateIssue(ctx, c, q.mutation(), q.Related)
	case catalog.TaskDeliveryFacts:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.TaskDeliveryFacts(ctx, c, q.Task)
	case catalog.IssueTimeline:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.IssueTimeline(ctx, c, q.ID, q.Cursor, q.Limit)
	case catalog.IssueSubscription:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.IssueSubscription(ctx, c, q.ID)
	case catalog.IssueSubscribe:
		if q.Active == nil {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.SetIssueSubscription(ctx, c, q.ID, q.Key, *q.Active)
	case catalog.IssueSubscriptionEvents:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.SubscribedIssueTimeline(ctx, c, q.ID, q.Cursor, q.Limit)
	case catalog.IssueLinks:
		if queries == nil {
			return nil, missing("ProjectQueries")
		}
		return queries.IssueTaskLinks(ctx, c, q.ID)
	case catalog.IssueLink:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.LinkIssueTask(ctx, c, ports.LinkIssueTask{IssueMutation: q.mutation(), Root: q.Task, Purpose: q.Purpose, Primary: q.Primary, Share: q.Share})
	case catalog.IssueDispatch:
		if commands == nil {
			return nil, missing("ProjectCommands")
		}
		return commands.QueueIssueDispatch(ctx, c, ports.QueueIssueDispatch{IssueMutation: q.mutation(), Agents: q.Agents,
			Plan: q.Plan, Continuation: q.Continuation, Repository: q.Repo, Node: q.Node, Spec: q.Spec, Purpose: q.Purpose, Share: q.Share})
	case catalog.IssueDispatchGet:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.IssueDispatchDetail(ctx, c, q.ID, q.Dispatch)
	case catalog.IssueTaskRead, catalog.IssueTaskAct:
		return g.issueTask(ctx, c, op, q)
	case catalog.DraftList:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.Drafts(ctx, c, q.Cursor, q.Limit)
	case catalog.DraftSave:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.SaveDraft(ctx, c, q.Key, q.Draft)
	case catalog.DraftPublish:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.PublishDraft(ctx, c, q.Key, q.DraftID, q.Revision, q.Selected, q.Launch)
	case catalog.TemplateList:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.Templates(ctx, c, q.Project, q.Cursor, q.Limit)
	case catalog.TemplateSave:
		if q.Template.Project != "" && q.Template.Project != q.Project {
			break
		}
		q.Template.Project = q.Project
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.SaveTemplate(ctx, c, q.Key, q.Template)
	case catalog.ViewList:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.Views(ctx, c, q.Project, q.Cursor, q.Limit)
	case catalog.ViewSave:
		if q.View.Project != "" && q.View.Project != q.Project {
			break
		}
		if e := q.View.Execution; e != nil {
			filters := map[string]any{}
			for key, value := range map[string]string{
				"display_phase": string(e.DisplayPhase), "responsible": string(e.Responsible), "node": string(e.Node),
			} {
				if value != "" {
					filters[key] = value
				}
			}
			if _, err := validate.ExecutionBoardQuery(filters); err != nil {
				return nil, err
			}
		}
		q.View.Project = q.Project
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.SaveView(ctx, c, q.Key, q.View)
	case catalog.PersonalInbox:
		return g.personalInbox(ctx, c, q)
	case catalog.InboxSnooze:
		if workbench == nil {
			return nil, missing("ProjectWorkbenchService")
		}
		return workbench.Snooze(ctx, c, q.Key, q.ID, q.Until)
	}
	return nil, contract.Error(ports.ErrUsage, nil)
}

func (g *Gateway) issueTask(ctx context.Context, c ports.Caller, op ports.Operation, q workbenchArgs) (any, error) {
	a := g.Backend.Workbench
	queries := g.Backend.ProjectQueries
	if a == nil {
		return nil, missing("ProjectWorkbenchService")
	}
	if queries == nil {
		return nil, missing("ProjectQueries")
	}
	target := ports.TaskTarget{TaskID: q.Root, ChildTaskID: q.Child}
	if op == catalog.IssueTaskAct {
		switch q.Operation {
		case ports.OpResume, ports.OpAnswer, ports.OpInputAdd, ports.OpAccept:
		default:
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		args, err := validate.StrictObject(q.Arguments)
		if err != nil {
			return nil, err
		}
		for _, key := range []string{"task_id", "child_task_id", "request_id", "foreground", "local_repo_path", "timeout_seconds"} {
			if _, exists := args[key]; exists {
				return nil, contract.Error(ports.ErrUsage, nil)
			}
		}
		if q.Operation == ports.OpAccept && args["occurrence_id"] == nil && (args["product_id"] == nil || args["run_id"] == nil) {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		intent := ports.IssueEffectRequest{Issue: q.ID, Target: target, Operation: q.Operation, Arguments: args}
		nativeKey, prior, err := a.BeginIssueEffect(ctx, c, q.Key, intent)
		if err != nil {
			return nil, err
		}
		if prior != nil {
			return prior, nil
		}
		args = maps.Clone(args)
		args["task_id"], args["request_id"] = string(q.Root), string(nativeKey)
		if q.Child != nil {
			args["child_task_id"] = string(*q.Child)
		}
		result := g.Call(ctx, c, q.Operation, args)
		if !result.OK {
			return result, nil
		}
		effect := ports.IssueTaskEffect{Action: q.Operation, Root: q.Root, Task: q.Root}
		if q.Child != nil {
			effect.Task = *q.Child
		}
		if q.Operation == ports.OpInputAdd {
			var record ports.InputRecord
			if json.Unmarshal(result.Data, &record) != nil {
				return nil, contract.Error(ports.ErrRequestUnresolved, nil)
			}
			effect.Task, effect.Revision, effect.State = record.TaskID, &record.Revision, ports.EffectApplied
		} else {
			var receipt ports.ControlReceipt
			if json.Unmarshal(result.Data, &receipt) != nil {
				return nil, contract.Error(ports.ErrRequestUnresolved, nil)
			}
			effect.Task, effect.Run, effect.State, effect.Command = receipt.Task.ID, receipt.RunID, receipt.State, receipt.Command
			if product, ok := args["product_id"].(string); ok {
				effect.Product = ports.ProductID(product)
				if run, ok := args["run_id"].(string); ok && q.Operation == ports.OpAccept && effect.Run == nil {
					bound := ports.RunID(run)
					effect.Run = &bound
				}
			} else if q.Operation == ports.OpAccept {
				var detail struct {
					Decision ports.DecisionReceipt `json:"decision"`
				}
				if json.Unmarshal(receipt.Detail, &detail) == nil && detail.Decision.Occurrence.TaskID == effect.Task {
					effect.Product = detail.Decision.Occurrence.ProductID
				}
			}
		}
		if !contract.ValidID(string(effect.Task), "task") || effect.State == "" || q.Child != nil && effect.Task != *q.Child || q.Child == nil && effect.Task != q.Root {
			return nil, contract.Error(ports.ErrRequestUnresolved, nil)
		}
		if err := a.FinishIssueEffect(ctx, c, q.Key, intent, effect); err != nil {
			return nil, contract.Error(ports.ErrRequestUnresolved, nil)
		}
		if err := a.AuthorizeIssueAction(ctx, c, q.ID, target, q.Operation); err != nil {
			return nil, err
		}
		return effect, nil
	}
	args := map[string]any{"task_id": string(q.Root)}
	if q.Child != nil {
		if q.Section == ports.EvidenceStallDiagnosis || q.Section == ports.EvidenceMergePreview {
			args["child_task_id"] = string(*q.Child)
		} else {
			args["task_id"] = string(*q.Child)
		}
	}
	switch q.Operation {
	case "", ports.OpTaskSurface:
		q.Operation = ports.OpTaskSurface
		args["details"] = true
	case ports.OpEvidence, ports.OpReviews, ports.OpDiff:
	default:
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	if q.Section != "" {
		if q.Operation != ports.OpEvidence || (q.Section != ports.EvidenceMergePreview && q.Section != ports.EvidenceStallDiagnosis && q.Section != ports.EvidenceRunUsage && q.Section != ports.EvidenceTimeline &&
			q.Section != ports.EvidenceHistory && q.Section != ports.EvidenceDiff && q.Section != ports.EvidenceAttempts && q.Section != ports.EvidenceVersionDiff && q.Section != ports.EvidenceManifest && q.Section != ports.EvidenceReviews && q.Section != ports.EvidenceUsage && q.Section != ports.EvidenceIncidents && q.Section != ports.EvidenceExecution) {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		args["section"] = string(q.Section)
	}
	if q.Limit > 0 {
		if q.Operation != ports.OpEvidence && q.Operation != ports.OpReviews {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		args["limit"] = q.Limit
	}
	if q.Section == ports.EvidenceMergePreview {
		for key, val := range map[string]string{"preview_mode": q.PreviewMode, "preview_cache": q.PreviewCache, "left": q.Left, "right": q.Right, "base_oid": q.BaseOID} {
			if val != "" {
				args[key] = val
			}
		}
	} else if q.Section == ports.EvidenceStallDiagnosis && q.Attempt == nil {
		if q.Run != "" {
			args["run_id"] = string(q.Run)
		}
	} else if q.Run != "" || q.Attempt != nil {
		if q.Run == "" || q.Attempt == nil || q.Operation != ports.OpDiff && (q.Operation != ports.OpEvidence || q.Section != ports.EvidenceDiff) {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		args["run_id"], args["attempt"] = string(q.Run), *q.Attempt
	}
	authorization := q.Operation
	if authorization == ports.OpTaskSurface {
		authorization = ports.OpStatus
	}
	authorized, err := a.IssueTaskContext(ctx, c, q.ID, target, authorization)
	if err != nil {
		return nil, err
	}
	if _, shared := ports.ProjectEvidence(authorized, c); shared && q.Operation == ports.OpTaskSurface {
		delete(args, "details")
	} else if q.Cursor != "" {
		cursor, err := strconv.ParseInt(q.Cursor, 10, 64)
		if err != nil {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		args["cursor"] = cursor
	}
	result := g.Call(authorized, c, q.Operation, args)
	if result.OK {
		if err := queries.AuthorizeIssueTask(ctx, c, q.ID, target, authorization); err != nil {
			return nil, err
		}
		if q.Section == ports.EvidenceRunUsage {
			var page ports.RunUsagePage
			if json.Unmarshal(result.Data, &page) != nil || page.Runs == nil {
				return nil, contract.Error(ports.ErrInvalidEvidence, nil)
			}
			id := q.Root
			if q.Child != nil {
				id = *q.Child
			}
			runs := make([]insightRun, 0, len(page.Runs))
			for _, run := range page.Runs {
				runs = append(runs, g.insightRun(run, q.ID, id, nil))
			}
			return map[string]any{"task_id": id, "runs": runs, "next_cursor": page.Next}, nil
		}
	}
	return result, nil
}

func (g *Gateway) personalInbox(ctx context.Context, c ports.Caller, q workbenchArgs) (any, error) {
	workbench := g.Backend.Workbench
	queries := g.Backend.ProjectQueries
	if workbench == nil {
		return nil, missing("ProjectWorkbenchService")
	}
	if queries == nil {
		return nil, missing("ProjectQueries")
	}
	switch q.Kind {
	case "", "assigned", "unassigned", "answer", "accept", "repair", "mention":
	default:
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	found, err := queries.FindIssues(ctx, c, ports.FindIssues{Project: q.Project, Cursor: q.Cursor, Limit: q.Limit})
	if err != nil {
		return nil, err
	}
	out := ports.ProjectPage[ports.IssueInboxItem]{Items: []ports.IssueInboxItem{}, NextCursor: found.NextCursor, HasMore: found.HasMore}
	for _, candidate := range found.Items {
		issue, role, mentioned, err := workbench.InboxIssue(ctx, c, candidate.ID)
		if err != nil || issue.Stage == ports.IssueArchived {
			continue
		}
		until, err := workbench.SnoozedUntil(ctx, c, issue.ID)
		if err != nil || until != nil && !q.Snoozed {
			continue
		}
		add := func(kind string, root, target ports.TaskID, question ports.RequestID) {
			if q.Kind != "" && q.Kind != kind {
				return
			}
			id := string(contract.SHA256([]byte(strings.Join([]string{string(issue.ID), kind, string(root), string(target), string(question)}, "/"))))
			out.Items = append(out.Items, ports.IssueInboxItem{ID: id, Issue: issue.ID, Title: issue.Title, Kind: kind, Root: root, Target: target, Question: question, Until: until})
		}
		if mentioned {
			add("mention", "", "", "")
		}
		if role == ports.ProjectGuest {
			continue
		}
		var repairPending bool
		if q.Kind == "" || q.Kind == "repair" {
			repair, pending, err := workbench.IssueRepairForInbox(ctx, c, issue.ID)
			repairPending = pending
			if err == nil && repair != nil {
				target := repair.Request.Target
				repairMember := target.TaskID
				if target.ChildTaskID != nil {
					repairMember = *target.ChildTaskID
				}
				add("repair", target.TaskID, repairMember, "")
				out.Items[len(out.Items)-1].Repair = repair
			}
		}
		if issue.Assignee != "" && issue.Assignee != c.Principal {
			continue
		}
		if issue.Assignee == "" {
			add("unassigned", "", "", "")
			continue
		}
		add("assigned", "", "", "")
		links, err := queries.IssueTaskLinks(ctx, c, issue.ID)
		if err != nil {
			continue
		}
		for _, link := range links {
			if !link.Primary {
				continue
			}
			view, err := g.taskSurface(ctx, c, map[string]any{"task_id": string(link.Root)})
			if err == nil {
				err = queries.AuthorizeIssueTask(ctx, c, issue.ID, ports.TaskTarget{TaskID: link.Root}, ports.OpStatus)
			}
			if err != nil {
				continue
			}
			for _, row := range append([]presentation.TaskSurfaceRow{view.Task}, view.Members...) {
				for _, question := range row.Questions {
					add("answer", link.Root, row.ID, question.ID)
				}
				for _, action := range row.Actions {
					if action.Name == "accept" {
						add("accept", link.Root, row.ID, "")
					}
				}
				switch row.Status {
				case "failed", "needs_repair", "rejected":
					if !repairPending {
						add("repair", link.Root, row.ID, "")
					}
				}
			}
		}
	}
	return out, nil
}
